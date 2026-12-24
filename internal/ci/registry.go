package ci

import (
	"context"
	"errors"
	"slices"
	"time"

	"go.uber.org/zap"

	"tide/internal/catalog"
	"tide/internal/plan"
	"tide/internal/settings"
	"tide/internal/store/pg"
)

// A registry's push event is discovery without the wait. It names a
// repository, not a service or an intent, so it does not become an intake
// by itself: Tide asks Kargo to look at the warehouses of the services that
// run that repository, and discovery then reads their freight at once
// instead of on its next pass. Whether the tag is one Kargo takes, and
// which of several new builds is the one to report, are decided exactly as
// discovery decides them every minute — Kargo's rules, newest only, nothing
// older than what runs.

// Push is one image a registry reports pushed.
type Push struct {
	// Image is the repository as the registry names it, host included. Only
	// the path is compared: the registry's own host name need not be the one
	// Argo CD uses for it.
	Image  string
	Tag    string
	Digest string
}

// maxPushing bounds events handled at once, per replica. A registry sends
// an event per tag, several per build; beyond this they are refused, the
// registry may retry, and discovery's own pass covers the rest.
const maxPushing = 16

// pushLooks is when discovery reads the freight after the warehouses are
// asked to look, each counted from the previous read: Kargo usually has the
// freight within seconds, and a slow scan still lands within the event's
// time. A service whose freight was judged is not read again.
var pushLooks = []time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second, 30 * time.Second}

// pushWork bounds handling one event, all looks included.
const pushWork = 2 * time.Minute

// pushBudget bounds starting services in one look, as discoverBudget does a
// pass.
const pushBudget = 20 * time.Second

var (
	// ErrNotDiscovering is a token no environment discovers builds with.
	ErrNotDiscovering = errors.New("no environment discovers builds with this token")
	// ErrBusy is too many events in flight.
	ErrBusy = errors.New("too many registry events in flight")
)

// Pushed takes a registry's push event. Whether the token may send one is
// answered now, events with nothing to push included, so a webhook set up
// with the wrong token fails where it is configured. The rest happens in the
// background: Kargo takes seconds to find the image.
//
// The token counts only for environments that discover builds with it, the
// same environments its discovery reports into.
func (s *Service) Pushed(ctx context.Context, tok *pg.CIToken, pushes []Push) error {
	envs, err := s.pushEnvs(ctx, tok)
	if err != nil {
		return err
	}
	if len(envs) == 0 {
		return ErrNotDiscovering
	}
	if len(pushes) == 0 {
		return nil
	}
	if s.pushing.Add(1) > maxPushing {
		s.pushing.Add(-1)
		return ErrBusy
	}
	go func() {
		defer s.pushing.Add(-1)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushWork)
		defer cancel()
		s.handlePushes(ctx, tok, envs, pushes)
	}()
	return nil
}

// pushEnvs are the environments that discover builds with this token and
// take releases from CI; none once the token is revoked. Asked again before
// every look, so revoking the token or turning discovery off stops an event
// already being handled, as it stops discovery's pass.
func (s *Service) pushEnvs(ctx context.Context, tok *pg.CIToken) ([]string, error) {
	tokens, err := s.PG.CI.ListTokens(ctx)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(tokens, func(t pg.CIToken) bool { return t.ID == tok.ID && t.RevokedAt == nil }) {
		return nil, nil
	}
	envs, err := s.Settings.Environments(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range envs.Items {
		if e.Discover != "" && e.Discover == tok.ID && e.CIMode() != settings.CIOff {
			out = append(out, e.Name)
		}
	}
	return out, nil
}

func (s *Service) handlePushes(ctx context.Context, tok *pg.CIToken, envs []string, pushes []Push) {
	if s.Hub == nil {
		return
	}
	snap, err := s.Hub.Snapshot(ctx, false)
	if err != nil {
		zap.L().Warn("ci registry: no catalog", zap.Error(err))
		return
	}
	jobs := pushJobs(snap, tok, envs, pushes)
	if len(jobs) == 0 {
		zap.L().Info("ci registry: no service runs the pushed repository, left to discovery", zap.String("image", pushes[0].Image))
		return
	}
	s.watch(ctx, jobs, pushLooks,
		func(ctx context.Context, j discoverJob) { s.Nudge(ctx, pg.CIIntake{Service: j.d.Service, Env: j.env}) },
		s.discoverService)
}

// pushJobs are the services in these environments whose running image is
// from a pushed repository, by path. A service that has never run an image
// of it is left to discovery's pass.
func pushJobs(snap *catalog.Snapshot, tok *pg.CIToken, envs []string, pushes []Push) []discoverJob {
	var jobs []discoverJob
	for _, env := range envs {
		for _, svc := range snap.Services {
			d := svc.Envs[env]
			if d == nil || d.ReadOnly || d.KargoProject == "" || d.KargoStage == "" {
				continue
			}
			for _, p := range pushes {
				if sameRepo(d.Image, p.Image) {
					jobs = append(jobs, discoverJob{tok: tok, env: env, d: d, source: SourceRegistry})
					break
				}
			}
		}
	}
	return jobs
}

// watch asks each job's warehouses to look, then reads each job's freight
// at the given intervals until its discovery mark moves — freight newer
// than the mark was seen and judged — or the looks run out. A build still
// waiting for its build time leaves the mark where it is and is read
// again; after the last look it is discovery's pass that finds it.
//
// A service without a mark yet is left to discovery's pass altogether: its
// first look only sets the mark at the newest freight, and asking Kargo
// first would put the pushed build behind that mark for good.
func (s *Service) watch(ctx context.Context, jobs []discoverJob, looks []time.Duration,
	refresh func(context.Context, discoverJob), look func(context.Context, discoverJob) error) {
	var marks []time.Time
	var marked []discoverJob
	for _, j := range jobs {
		since, _, ok, err := s.PG.CI.DiscoveryMark(ctx, j.env, j.d.Service)
		if err != nil {
			zap.L().Warn("ci registry: reading the mark failed", zap.String("service", j.d.Service), zap.String("env", j.env), zap.Error(err))
			return
		}
		if !ok {
			zap.L().Info("ci registry: discovery has not looked at this service yet, left to it", zap.String("service", j.d.Service), zap.String("env", j.env))
			continue
		}
		marked, marks = append(marked, j), append(marks, since)
	}
	jobs = marked
	for _, j := range jobs {
		refresh(ctx, j)
	}
	for _, wait := range looks {
		if len(jobs) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			left(jobs, ctx.Err())
			return
		case <-time.After(wait):
		}
		envs, err := s.pushEnvs(ctx, jobs[0].tok)
		if err != nil {
			left(jobs, err)
			return
		}
		var allowed []discoverJob
		var kept []time.Time
		for i, j := range jobs {
			if slices.Contains(envs, j.env) {
				allowed, kept = append(allowed, j), append(kept, marks[i])
			} else {
				zap.L().Info("ci registry: the token no longer discovers here, stopped", zap.String("service", j.d.Service), zap.String("env", j.env))
			}
		}
		jobs, marks = allowed, kept
		// A memo of its own each look: one carried over would answer
		// with the freight as it was before Kargo found the image.
		sweep(plan.WithMemo(ctx, plan.NewMemo()), jobs, 0, discoverRead, pushBudget, look)
		if ctx.Err() != nil {
			left(jobs, ctx.Err())
			return
		}
		var next []discoverJob
		kept = nil
		for i, j := range jobs {
			since, _, _, err := s.PG.CI.DiscoveryMark(ctx, j.env, j.d.Service)
			if err != nil {
				left(jobs, err)
				return
			}
			if !since.After(marks[i]) {
				next, kept = append(next, j), append(kept, marks[i])
			}
		}
		jobs, marks = next, kept
	}
	left(jobs, nil)
}

// left says which services a push event leaves to discovery's pass.
func left(jobs []discoverJob, why error) {
	for _, j := range jobs {
		zap.L().Info("ci registry: no new freight judged yet, left to discovery", zap.String("service", j.d.Service), zap.String("env", j.env), zap.Error(why))
	}
}
