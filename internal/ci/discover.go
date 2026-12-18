package ci

import (
	"context"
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
	var on []settings.Environment
	for _, e := range envs.Items {
		if e.Discover != "" && e.CIMode() != settings.CIOff {
			on = append(on, e)
		}
	}
	names := make([]string, 0, len(on))
	for _, e := range on {
		names = append(names, e.Name)
	}
	if err := s.PG.CI.ForgetDiscovery(ctx, names); err != nil {
		zap.L().Warn("ci discovery: dropping marks failed", zap.Error(err))
	}
	if len(on) == 0 {
		return
	}
	tokens, err := s.PG.CI.ListTokens(ctx)
	if err != nil {
		zap.L().Warn("ci discovery: listing tokens failed", zap.Error(err))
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
	for _, e := range on {
		i := slices.IndexFunc(tokens, func(t pg.CIToken) bool { return t.ID == e.Discover && t.RevokedAt == nil })
		if i < 0 {
			// Revoked after the setting was saved: that is how discovery is
			// stopped in a hurry, so stop.
			zap.L().Warn("ci discovery: the environment's token is revoked or gone", zap.String("env", e.Name))
			continue
		}
		for _, svc := range snap.Services {
			d := svc.Envs[e.Name]
			if d == nil || d.KargoProject == "" || d.KargoStage == "" {
				continue
			}
			s.discoverService(ctx, &tokens[i], e.Name, d)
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

// ingest turns the freight that is new since the service's mark into
// intakes and moves the mark. The first look only sets the mark: what is
// already there was not just built.
func (s *Service) ingest(ctx context.Context, tok *pg.CIToken, env, service string, cands []plan.Candidate,
	labels func(plan.Candidate) map[string]string) error {
	mark, seen, err := s.PG.CI.DiscoveryMark(ctx, env, service)
	if err != nil {
		return err
	}
	news, newest := fresh(cands, mark)
	if !seen {
		if newest.IsZero() {
			newest = time.Now()
		}
		return s.PG.CI.SetDiscoveryMark(ctx, env, service, newest)
	}
	for _, c := range news {
		// The mark is inclusive (freight made in the same second as the last
		// one seen is not lost), so an image can come round again; and a
		// pipeline may have reported it after all. Either way it is not new.
		if _, err := s.PG.CI.IntakeByKey(ctx, pg.ScopedKey(service, env, c.Digest)); err == nil {
			continue
		}
		req := fromLabels(labels(c))
		req.Service, req.Env, req.Digest, req.Image = service, env, c.Digest, imageRef(c)
		if _, _, err := s.Accept(ctx, tok, req); err != nil {
			zap.L().Warn("ci discovery: the new build was refused", zap.String("service", service), zap.String("env", env),
				zap.String("digest", c.Digest), zap.Error(err))
			continue
		}
		zap.L().Info("ci discovery: new build", zap.String("service", service), zap.String("env", env), zap.String("digest", c.Digest))
	}
	if newest.IsZero() {
		return nil
	}
	return s.PG.CI.SetDiscoveryMark(ctx, env, service, newest)
}

// fresh picks the freight made at or after mark that could be released, and
// the newest creation time among all of it.
func fresh(cands []plan.Candidate, mark time.Time) (news []plan.Candidate, newest time.Time) {
	for _, c := range cands {
		if c.CreatedAt == nil || c.Digest == "" {
			continue
		}
		if c.CreatedAt.After(newest) {
			newest = *c.CreatedAt
		}
		// Stale freight sits under a repository the warehouse dropped; it
		// cannot be promoted, so it is no build to report.
		if c.Stale == "" && !c.CreatedAt.Before(mark) {
			news = append(news, c)
		}
	}
	return news, newest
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
	if v := strings.TrimSpace(l[LabelJira]); v != "" && release.ValidJira(v) {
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
