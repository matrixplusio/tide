package ci

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.uber.org/zap"

	"tide/internal/catalog"
	"tide/internal/plan"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/store/pg"
	"tide/internal/upstream/registry"
	"tide/internal/validate"
)

// Discovery is for sites whose pipelines cannot reach Tide: the image gets
// here some other way (a registry replicating it, say), Kargo finds it, and
// nobody tells Tide. So Tide reads the freight itself, and every image that
// is new since it last looked becomes an intake exactly as a pipeline's
// report would — same policy, same approvals, same notifications, under the
// CI token the environment names.

// discoverRead bounds reading one service's freight and images: under the
// upstream client's own 30s, so it is this limit that ends the wait.
const discoverRead = 20 * time.Second

// discoverBudget bounds starting services in one pass, under the minute
// between passes. What a pass does not reach, the next one starts with.
const discoverBudget = 50 * time.Second

// discoverWrite bounds recording what was found. Apart from the read limit:
// running out of time to read must not cut an intake off from its audit
// entry, or a mark from the intake it follows.
const discoverWrite = 10 * time.Second

// DefaultDiscoverEvery is how often freight is read. Kargo's own interval is
// minutes, so looking every pass of the intake worker would only ask the
// same question three times over.
const DefaultDiscoverEvery = time.Minute

// Labels a pipeline can put on the image to say where it came from. The two
// OCI ones are what most build tools already write.
const (
	LabelRevision = "org.opencontainers.image.revision"
	LabelSource   = "org.opencontainers.image.source"
	LabelPipeline = "tide.io/pipeline"
	LabelActor    = "tide.io/actor"
	LabelReason   = "tide.io/reason"
	LabelJira     = "tide.io/jira"
)

func (s *Service) discoverEvery() time.Duration {
	if s.DiscoverEvery > 0 {
		return s.DiscoverEvery
	}
	return DefaultDiscoverEvery
}

// discover makes one pass over every environment that discovers builds.
// Failures are logged and the pass goes on: one unreachable project must not
// stop the rest, and the next pass tries again.
func (s *Service) discover(ctx context.Context) {
	envs, err := s.Settings.Environments(ctx)
	if err != nil {
		zap.L().Warn("ci discovery: reading environments failed", zap.Error(err))
		return
	}
	tokens, err := s.PG.CI.ListTokens(ctx)
	if err != nil {
		zap.L().Warn("ci discovery: listing tokens failed", zap.Error(err))
		return
	}
	// An environment whose token is revoked or gone counts as off, marks
	// and all: revoking is how discovery is stopped in a hurry, and pointing
	// it at a new token afterwards must start from that moment, not release
	// everything built in between.
	type enabled struct {
		env settings.Environment
		tok *pg.CIToken
	}
	var on []enabled
	for _, e := range envs.Items {
		if e.Discover == "" || e.CIMode() == settings.CIOff {
			continue
		}
		i := slices.IndexFunc(tokens, func(t pg.CIToken) bool { return t.ID == e.Discover && t.RevokedAt == nil })
		if i < 0 {
			zap.L().Warn("ci discovery: the environment's token is revoked or gone", zap.String("env", e.Name))
			continue
		}
		on = append(on, enabled{e, &tokens[i]})
	}
	names := make([]string, 0, len(on))
	for _, r := range on {
		names = append(names, r.env.Name)
	}
	if err := s.PG.CI.ForgetDiscovery(ctx, names); err != nil {
		zap.L().Warn("ci discovery: dropping marks failed", zap.Error(err))
		return
	}
	if len(on) == 0 {
		return
	}
	snap, err := s.Hub.Snapshot(ctx, false)
	if err != nil {
		zap.L().Warn("ci discovery: no catalog", zap.Error(err))
		return
	}
	// One memo for the pass: services of one Kargo project share its
	// freight and stage lists.
	ctx = plan.WithMemo(ctx, plan.NewMemo())
	var jobs []discoverJob
	for _, r := range on {
		jobs = append(jobs, discoverJobs(snap, r.env.Name, r.tok)...)
	}
	next := sweep(ctx, jobs, int(s.discoverFrom.Load()), discoverRead, discoverBudget, s.discoverService)
	s.discoverFrom.Store(int64(next))
}

// discoverJobs lists the services in env discovery can look at: those
// released through a Kargo Stage. A read-only upstream has none to look at.
func discoverJobs(snap *catalog.Snapshot, env string, tok *pg.CIToken) []discoverJob {
	var jobs []discoverJob
	for _, svc := range snap.Services {
		d := svc.Envs[env]
		if d == nil || d.ReadOnly || d.KargoProject == "" || d.KargoStage == "" {
			continue
		}
		jobs = append(jobs, discoverJob{tok: tok, env: env, d: d})
	}
	return jobs
}

type discoverJob struct {
	tok *pg.CIToken
	env string
	d   *catalog.Deployment
	// source is what the audit trail calls an intake this job makes:
	// SourceRegistry when a push event asked for the look.
	source string
}

// sweep runs the jobs in turn from start, each under its own read limit,
// starting none once budget is spent, and returns where the next pass should
// start: the first job this one did not run, so every service gets its turn
// however often passes are cut short.
//
// An upstream whose read runs out of time is not asked again this pass:
// every service behind it would wait the same. Starting the next pass at its
// first skipped service means one service that always hangs does not keep
// the others behind the same upstream unread.
func sweep(ctx context.Context, jobs []discoverJob, start int, limit, budget time.Duration, run func(context.Context, discoverJob) error) int {
	n := len(jobs)
	if n == 0 {
		return 0
	}
	start %= n
	end := time.Now().Add(budget)
	slow := map[string]bool{}
	var skipped []string
	next := -1
	for k := range n {
		i := (start + k) % n
		j := jobs[i]
		if ctx.Err() != nil || time.Now().After(end) {
			if ctx.Err() != nil {
				zap.L().Info("ci discovery: pass stopped", zap.Error(ctx.Err()))
			} else {
				zap.L().Warn("ci discovery: pass out of time, the rest go first next pass", zap.Int("left", n-k), zap.Duration("budget", budget))
			}
			if next < 0 {
				next = i
			}
			break
		}
		if slow[j.d.Upstream] {
			skipped = append(skipped, j.env+"/"+j.d.Service)
			if next < 0 {
				next = i
			}
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, limit)
		err := run(rctx, j)
		cancel()
		var sr slowReadError
		switch {
		case ctx.Err() != nil:
		case errors.As(err, &sr):
			slow[j.d.Upstream] = true
			zap.L().Warn("ci discovery: upstream too slow, left for the next pass", zap.String("upstream", j.d.Upstream),
				zap.String("service", j.d.Service), zap.String("env", j.env), zap.Duration("limit", limit))
		case err != nil:
			zap.L().Warn("ci discovery: looking for new builds failed", zap.String("service", j.d.Service), zap.String("env", j.env), zap.Error(err))
		}
	}
	if len(skipped) > 0 {
		zap.L().Warn("ci discovery: skipped behind a slow upstream", zap.Strings("services", skipped))
	}
	if next < 0 {
		return start
	}
	return next
}

// slowReadError is reading an upstream running out of time: the upstream's doing,
// and a reason to leave it alone this pass. A write running out is not.
type slowReadError struct{ error }

func (e slowReadError) Unwrap() error { return e.error }

// discoverService reads one service's freight under ctx's read limit and
// records what it found under a limit of its own.
func (s *Service) discoverService(ctx context.Context, j discoverJob) error {
	tok, env, d := j.tok, j.env, j.d
	cands, err := plan.List(ctx, s.Hub, d, nil, true)
	if err == nil {
		// List leaves out build times it could not read in time rather
		// than fail; a list cut short is no list to judge by.
		err = ctx.Err()
	}
	if err != nil {
		if ctx.Err() != nil {
			return slowReadError{err}
		}
		return err
	}
	// A stage fed by another stage takes promoted freight, not new builds:
	// the same reason Accept refuses a pipeline's report for it.
	if !cands.Direct {
		return nil
	}
	// Labels are optional, but not when reading them ran out of time: the
	// build would go in without them for good. Read with the read limit, and
	// a timeout is a slow read like any other.
	labels := func(c plan.Candidate) (map[string]string, error) {
		cl, err := s.Hub.ClientsFor(ctx, env)
		if err == nil {
			var img *registry.Image
			if img, err = s.Hub.Inspect(ctx, cl, c.Image, c.Digest); err == nil {
				return img.Labels, nil
			}
		}
		if ctx.Err() != nil {
			return nil, slowReadError{err}
		}
		return nil, nil
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), discoverWrite)
	defer cancel()
	return s.ingestLocked(wctx, tok, cmp.Or(j.source, SourceDiscovery), env, d.Service, cands.Items, labels, liveOf(d, cands.StageFreight))
}

// maxLocked bounds the service locks this process holds at once: each holds
// a pool connection while the work it guards needs others.
const maxLocked = 4

// ingestLocked is ingest under the service's lock. A service is read from
// more than one place — discovery's pass and the looks a registry's push
// asks for, on any replica — and two ingests that each read the mark before
// the other moved it would each report a build: the newest, and an older
// one the other read first. Under the lock the second reads the mark the
// first moved, and its older pick is no longer new. When the lock is held
// elsewhere, or this process holds too many, the service is skipped: the
// next look or pass reads it again.
func (s *Service) ingestLocked(ctx context.Context, tok *pg.CIToken, source, env, service string, cands []plan.Candidate,
	labels func(plan.Candidate) (map[string]string, error), now live) error {
	if s.locked.Add(1) > maxLocked {
		s.locked.Add(-1)
		zap.L().Debug("ci discovery: too many services being judged, left for later", zap.String("service", service), zap.String("env", env))
		return nil
	}
	defer s.locked.Add(-1)
	ok, err := pg.TryLocked(ctx, s.PG.DB(), pg.LockClassCIService, env+"/"+service, func() error {
		return s.ingest(ctx, tok, source, env, service, cands, labels, now)
	})
	if err == nil && !ok {
		zap.L().Debug("ci discovery: service being judged elsewhere, left for later", zap.String("service", service), zap.String("env", env))
	}
	return err
}

// live is what the stage runs. freight is the stage's freight as read this
// pass. The rest is the catalog's, which may be older: cached is the freight
// it last saw in the stage, and image, digest and builtAt the image it took
// to be running — that freight's, or failing that the first Argo CD lists.
type live struct {
	freight, cached string
	image, digest   string
	builtAt         *time.Time
}

func liveOf(d *catalog.Deployment, stageFreight string) live {
	return live{freight: stageFreight, cached: d.Freight, image: d.Image, digest: d.Digest, builtAt: d.BuiltAt}
}

// ingest turns what is new in a service's freight since its mark into at
// most one intake, and moves the mark. The first look only sets the mark:
// what is already there was not just built.
//
// One intake a pass, for the newest new freight only. Freight can appear in
// bulk that is not new at all — a Kargo project or warehouse recreated, a
// subscription changed — and every image it lists comes back with a fresh
// creation time. Reporting each of them would release whichever one did not
// fail first, which is how an older image ends up replacing the running one.
// Hence also: nothing older than what runs, and not what runs.
func (s *Service) ingest(ctx context.Context, tok *pg.CIToken, source, env, service string, cands []plan.Candidate,
	labels func(plan.Candidate) (map[string]string, error), now live) error {
	mark, seen, ok, err := s.PG.CI.DiscoveryMark(ctx, env, service)
	if err != nil {
		return err
	}
	newest, atNewest := latest(cands)
	key := env + "/" + service
	if !ok {
		s.waiting.Delete(key)
		// Zero when there is no freight yet: every freight after that is new.
		// Not Tide's clock — freight is stamped by Kargo's cluster, and a
		// clock running ahead here would hide the first build for good.
		return s.PG.CI.SetDiscoveryMark(ctx, env, service, newest, atNewest)
	}
	switch c, res := pick(cands, mark, seen, now); res {
	case pickUnsure:
		// A build already reported needs no age: it is handled either way.
		known, err := s.PG.CI.KnownDigest(ctx, service, env, c.Digest)
		if err != nil {
			return err
		}
		if !known {
			// Left where it was, so the build is reported once its age can
			// be told. An image without a build time waits here for good:
			// said once per build, not every pass.
			if prev, loaded := s.waiting.Swap(key, c.Digest); !loaded || prev != c.Digest {
				zap.L().Warn("ci discovery: a new build is waiting until its build time and the running one's can be read",
					zap.String("service", service), zap.String("env", env), zap.String("digest", c.Digest))
			}
			return nil
		}
	case pickNew:
		if err := s.report(ctx, tok, env, service, c, labels, source); err != nil {
			// Left where it was, so the next pass tries again.
			return err
		}
	}
	s.waiting.Delete(key)
	if newest.IsZero() {
		return nil
	}
	return s.PG.CI.SetDiscoveryMark(ctx, env, service, newest, atNewest)
}

// report takes one new image in as a pipeline's report of it would be.
// Refusals are recorded and announced by Accept and are an answer; any other
// error is not, and is returned so the mark does not move past the image.
func (s *Service) report(ctx context.Context, tok *pg.CIToken, env, service string, c plan.Candidate,
	labels func(plan.Candidate) (map[string]string, error), source string) error {
	// A pipeline may have reported this image after all, under a key of its
	// own choosing; or it came round again. Either way it is not new.
	known, err := s.PG.CI.KnownDigest(ctx, service, env, c.Digest)
	if err != nil || known {
		return err
	}
	l, err := labels(c)
	if err != nil {
		return err
	}
	req := fromLabels(l)
	req.Service, req.Env, req.Digest, req.Image, req.Source = service, env, c.Digest, imageRef(c), source
	_, accepted, err := s.Accept(ctx, tok, req)
	if err != nil {
		if refused(err) {
			zap.L().Warn("ci "+source+": the new build was refused", zap.String("service", service), zap.String("env", env),
				zap.String("digest", c.Digest), zap.Error(err))
			return nil
		}
		return err
	}
	if !accepted {
		return nil
	}
	zap.L().Info("ci "+source+": new build", zap.String("service", service), zap.String("env", env), zap.String("digest", c.Digest))
	return nil
}

// refused is Accept turning a report away, which it has already recorded.
func refused(err error) bool {
	return errors.Is(err, ErrEnvUnknown) || errors.Is(err, ErrCIDisabled) || errors.Is(err, ErrNotDeployed) || errors.Is(err, ErrNotDirect)
}

// latest is the newest creation time among the freight, and the digests
// created then. Stale freight counts: it is freight Kargo holds, and leaving
// it out would bring it back as new on the next look.
func latest(cands []plan.Candidate) (newest time.Time, digests []string) {
	for _, c := range cands {
		if c.CreatedAt == nil || c.Digest == "" {
			continue
		}
		switch at := second(c.CreatedAt); {
		case at.After(newest):
			newest, digests = at, []string{c.Digest}
		case at.Equal(newest):
			digests = append(digests, c.Digest)
		}
	}
	return newest, digests
}

// pick is the one freight worth reporting: the newest made after the mark
// (or in the mark's second and not seen then) that can be released, is not
// what runs, and was not built before what runs.
//
// Whether it was built before needs both build times, and the registry does
// not always give them (unreachable, rate limited, an image without one).
// Without them it is pickUnsure: reporting anyway is how a recreated
// warehouse would roll a service back.
func pick(cands []plan.Candidate, mark time.Time, seen []string, now live) (plan.Candidate, pickResult) {
	mark = mark.Truncate(time.Second)
	var current *plan.Candidate
	for i := range cands {
		if now.freight != "" && cands[i].Freight == now.freight || now.freight == "" && cands[i].Current {
			current = &cands[i]
		}
	}
	var best *plan.Candidate
	for i := range cands {
		c := &cands[i]
		if c.CreatedAt == nil || c.Digest == "" || c.Stale != "" || second(c.CreatedAt).Before(mark) {
			continue
		}
		if second(c.CreatedAt).Equal(mark) && slices.Contains(seen, c.Digest) {
			continue
		}
		if best == nil || c.CreatedAt.After(*best.CreatedAt) {
			best = c
		}
	}
	if best == nil {
		return plan.Candidate{}, pickNone
	}
	// The catalog's image counts only for this repository and only with a
	// digest: a service runs more than one image, and one the registry does
	// not know — a new service's placeholder — is not a build that runs.
	argo := now.digest != "" && sameRepo(now.image, best.Image)
	if current != nil && strings.EqualFold(best.Digest, current.Digest) || argo && strings.EqualFold(best.Digest, now.digest) {
		return plan.Candidate{}, pickNone
	}
	// Either freight counts as running: a stage that read back empty after
	// the catalog saw freight in it is more likely misread than emptied.
	if now.freight == "" && now.cached == "" && !argo {
		return *best, pickNew
	}
	var built *time.Time
	switch {
	case current != nil && current.BuiltAt != nil:
		built = current.BuiltAt
	case argo && (current != nil && strings.EqualFold(current.Digest, now.digest) ||
		current == nil && (now.freight == "" || now.freight == now.cached)):
		// The catalog's build time, only while it is for what runs now: just
		// after a promotion it is still the previous freight's, and a build
		// between the two would pass as newer.
		built = now.builtAt
	}
	if built == nil || best.BuiltAt == nil {
		return *best, pickUnsure
	}
	if best.BuiltAt.Before(*built) {
		return plan.Candidate{}, pickNone
	}
	return *best, pickNew
}

type pickResult int

const (
	pickNone   pickResult = iota // nothing new to report
	pickNew                      // report it
	pickUnsure                   // new, but its age against what runs is unknown
)

func sameRepo(a, b string) bool {
	_, ra := registry.SplitImage(a)
	_, rb := registry.SplitImage(b)
	return ra != "" && ra == rb
}

// second is a freight's creation time as Kargo stamps it, whole seconds.
// The mark comes back from PostgreSQL with microseconds at most; comparing
// anything finer would make freight seen at the mark look new.
func second(t *time.Time) time.Time { return t.Truncate(time.Second) }

func imageRef(c plan.Candidate) string {
	if c.Tag == "" {
		return c.Image
	}
	return c.Image + ":" + c.Tag
}

// fromLabels reads what a pipeline wrote on the image. Labels are whatever
// the image says, so each value is held to the same rules a pipeline's
// report is, and one that fails them is left out rather than refusing the
// build: the image is real even if its paperwork is not.
func fromLabels(l map[string]string) Request {
	var r Request
	if v := strings.TrimSpace(l[LabelRevision]); len(v) >= 7 && len(v) <= 64 && isHex(v) {
		r.Commit = v
	}
	if v := strings.TrimSpace(l[LabelSource]); len(v) <= 500 && v != "" && validate.HTTPURL("repo", v, false, validate.AnyURL) == nil {
		r.Repo = v
	}
	if v := strings.TrimSpace(l[LabelPipeline]); len(v) <= 500 && v != "" && validate.HTTPURL("pipeline", v, false, validate.AnyURL) == nil {
		r.Pipeline = v
	}
	if v := strings.TrimSpace(l[LabelActor]); len([]rune(v)) <= 100 && !strings.ContainsFunc(v, unicode.IsControl) {
		r.Actor = v
	}
	if v := strings.TrimSpace(l[LabelReason]); v != "" {
		r.Reason = clipRunes(strings.Map(func(c rune) rune {
			if c != '\n' && unicode.IsControl(c) {
				return -1
			}
			return c
		}, v), 2000)
	}
	if v := strings.ToUpper(strings.TrimSpace(l[LabelJira])); v != "" && release.ValidJira(v) {
		r.JiraTicket = v
	}
	return r
}

func isHex(s string) bool {
	return !strings.ContainsFunc(s, func(c rune) bool { return !strings.ContainsRune("0123456789abcdefABCDEF", c) })
}

func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
