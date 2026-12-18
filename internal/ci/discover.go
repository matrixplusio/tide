package ci

import (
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
	"tide/internal/validate"
)

// Discovery is for sites whose pipelines cannot reach Tide: the image gets
// here some other way (a registry replicating it, say), Kargo finds it, and
// nobody tells Tide. So Tide reads the freight itself, and every image that
// is new since it last looked becomes an intake exactly as a pipeline's
// report would — same policy, same approvals, same notifications, under the
// CI token the environment names.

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

// discoverDue reports whether a discovery pass is due, and claims it.
func (s *Service) discoverDue(now time.Time) bool {
	last := s.discovered.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < s.discoverEvery() {
		return false
	}
	return s.discovered.CompareAndSwap(last, now.UnixNano())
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
	type running struct {
		env settings.Environment
		tok *pg.CIToken
	}
	var on []running
	for _, e := range envs.Items {
		if e.Discover == "" || e.CIMode() == settings.CIOff {
			continue
		}
		i := slices.IndexFunc(tokens, func(t pg.CIToken) bool { return t.ID == e.Discover && t.RevokedAt == nil })
		if i < 0 {
			zap.L().Warn("ci discovery: the environment's token is revoked or gone", zap.String("env", e.Name))
			continue
		}
		on = append(on, running{e, &tokens[i]})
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
	for _, r := range on {
		for _, svc := range snap.Services {
			d := svc.Envs[r.env.Name]
			if d == nil || d.KargoProject == "" || d.KargoStage == "" {
				continue
			}
			s.discoverService(ctx, r.tok, r.env.Name, d)
		}
	}
}

func (s *Service) discoverService(ctx context.Context, tok *pg.CIToken, env string, d *catalog.Deployment) {
	cands, err := plan.List(ctx, s.Hub, d, nil, true)
	if err != nil {
		zap.L().Warn("ci discovery: listing freight failed", zap.String("service", d.Service), zap.String("env", env), zap.Error(err))
		return
	}
	// A stage fed by another stage takes promoted freight, not new builds:
	// the same reason Accept refuses a pipeline's report for it.
	if !cands.Direct {
		return
	}
	labels := func(c plan.Candidate) map[string]string {
		cl, err := s.Hub.ClientsFor(ctx, env)
		if err != nil {
			return nil
		}
		img, err := s.Hub.Inspect(ctx, cl, c.Image, c.Digest)
		if err != nil {
			return nil
		}
		return img.Labels
	}
	if err := s.ingest(ctx, tok, env, d.Service, cands.Items, labels); err != nil {
		zap.L().Warn("ci discovery: recording new builds failed", zap.String("service", d.Service), zap.String("env", env), zap.Error(err))
	}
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
func (s *Service) ingest(ctx context.Context, tok *pg.CIToken, env, service string, cands []plan.Candidate,
	labels func(plan.Candidate) map[string]string) error {
	mark, seen, ok, err := s.PG.CI.DiscoveryMark(ctx, env, service)
	if err != nil {
		return err
	}
	newest, atNewest := latest(cands)
	if !ok {
		// Zero when there is no freight yet: every freight after that is new.
		// Not Tide's clock — freight is stamped by Kargo's cluster, and a
		// clock running ahead here would hide the first build for good.
		return s.PG.CI.SetDiscoveryMark(ctx, env, service, newest, atNewest)
	}
	if c, found := pick(cands, mark, seen); found {
		if err := s.report(ctx, tok, env, service, c, labels); err != nil {
			// Left where it was, so the next pass tries again.
			return err
		}
	}
	if newest.IsZero() {
		return nil
	}
	return s.PG.CI.SetDiscoveryMark(ctx, env, service, newest, atNewest)
}

// report takes one new image in as a pipeline's report of it would be.
// Refusals are recorded and announced by Accept and are an answer; any other
// error is not, and is returned so the mark does not move past the image.
func (s *Service) report(ctx context.Context, tok *pg.CIToken, env, service string, c plan.Candidate,
	labels func(plan.Candidate) map[string]string) error {
	// A pipeline may have reported this image after all, under a key of its
	// own choosing; or it came round again. Either way it is not new.
	known, err := s.PG.CI.KnownDigest(ctx, service, env, c.Digest)
	if err != nil || known {
		return err
	}
	req := fromLabels(labels(c))
	req.Service, req.Env, req.Digest, req.Image, req.Source = service, env, c.Digest, imageRef(c), SourceDiscovery
	if _, _, err := s.Accept(ctx, tok, req); err != nil {
		if refused(err) {
			zap.L().Warn("ci discovery: the new build was refused", zap.String("service", service), zap.String("env", env),
				zap.String("digest", c.Digest), zap.Error(err))
			return nil
		}
		return err
	}
	zap.L().Info("ci discovery: new build", zap.String("service", service), zap.String("env", env), zap.String("digest", c.Digest))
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
		switch {
		case c.CreatedAt.After(newest):
			newest, digests = *c.CreatedAt, []string{c.Digest}
		case c.CreatedAt.Equal(newest):
			digests = append(digests, c.Digest)
		}
	}
	return newest, digests
}

// pick is the one freight worth reporting: the newest made after the mark
// (or in the mark's second and not seen then) that can be released, is not
// what runs, and was not built before what runs.
func pick(cands []plan.Candidate, mark time.Time, seen []string) (plan.Candidate, bool) {
	var current *plan.Candidate
	for i := range cands {
		if cands[i].Current {
			current = &cands[i]
		}
	}
	var best *plan.Candidate
	for i := range cands {
		c := &cands[i]
		if c.CreatedAt == nil || c.Digest == "" || c.Stale != "" || c.CreatedAt.Before(mark) {
			continue
		}
		if c.CreatedAt.Equal(mark) && slices.Contains(seen, c.Digest) {
			continue
		}
		if best == nil || c.CreatedAt.After(*best.CreatedAt) {
			best = c
		}
	}
	if best == nil || best.Current || current != nil && best.Digest == current.Digest {
		return plan.Candidate{}, false
	}
	if current != nil && current.BuiltAt != nil && best.BuiltAt != nil && best.BuiltAt.Before(*current.BuiltAt) {
		return plan.Candidate{}, false
	}
	return *best, true
}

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
