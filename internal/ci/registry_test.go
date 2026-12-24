package ci

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/plan"
	"tide/internal/settings"
	"tide/internal/store/pg"
)

func deployed(service, env, image string) *catalog.Deployment {
	return &catalog.Deployment{Service: service, Env: env, Image: image, KargoProject: "acme", KargoStage: service + "-" + env}
}

// A push names a repository; the services to look at are those running an
// image of it, by path, in the environments the token discovers for.
func TestPushJobsFindTheServicesRunningTheRepository(t *testing.T) {
	tok := &pg.CIToken{ID: "t"}
	snap := &catalog.Snapshot{Services: []catalog.Service{
		{Name: "cart", Envs: map[string]*catalog.Deployment{
			"dev": deployed("cart", "dev", "harbor.internal.example.com/acme/cart"),
			"qa":  deployed("cart", "qa", "harbor.internal.example.com/acme/cart"),
		}},
		{Name: "billing", Envs: map[string]*catalog.Deployment{"dev": deployed("billing", "dev", "harbor.internal.example.com/acme/billing")}},
		{Name: "manual", Envs: map[string]*catalog.Deployment{"dev": {Service: "manual", Env: "dev", Image: "harbor.internal.example.com/acme/cart"}}},
		{Name: "fresh", Envs: map[string]*catalog.Deployment{"dev": deployed("fresh", "dev", "")}},
	}}
	pushes := []Push{
		{Image: "registry.example.com/acme/cart", Tag: "v2"},
		{Image: "registry.example.com/acme/cart", Tag: "cache"},
	}
	jobs := pushJobs(snap, tok, []string{"dev"}, pushes)
	if len(jobs) != 1 || jobs[0].d.Service != "cart" || jobs[0].env != "dev" || jobs[0].source != SourceRegistry || jobs[0].tok != tok {
		t.Fatalf("jobs = %+v", jobs)
	}
	if jobs := pushJobs(snap, tok, []string{"dev", "qa"}, pushes[:1]); len(jobs) != 2 {
		t.Fatalf("two environments: %d jobs", len(jobs))
	}
	if jobs := pushJobs(snap, tok, []string{"dev"}, []Push{{Image: "registry.example.com/globex/cart"}}); len(jobs) != 0 {
		t.Fatalf("another repository matched: %+v", jobs)
	}
}

func TestPushedNeedsAnEnvironmentDiscoveringWithTheToken(t *testing.T) {
	x, tok := service(t)
	ctx := context.Background()
	other := "22222222-2222-2222-2222-222222222222"
	save := func(items ...settings.Environment) {
		t.Helper()
		if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: items}); err != nil {
			t.Fatal(err)
		}
	}
	push := []Push{{Image: "registry.example.com/acme/cart", Tag: "v1", Digest: digestA}}

	// A pipeline's token: valid, but no environment discovers with it.
	save(settings.Environment{Name: "dev", Tier: "development", CI: settings.CIApprove})
	for _, p := range [][]Push{push, nil} {
		if err := x.Pushed(ctx, tok, p); !errors.Is(err, ErrNotDiscovering) {
			t.Fatalf("a token no environment discovers with: %v", err)
		}
	}
	save(settings.Environment{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: other})
	if err := x.Pushed(ctx, tok, push); !errors.Is(err, ErrNotDiscovering) {
		t.Fatalf("another token's environment: %v", err)
	}
	save(settings.Environment{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
		settings.Environment{Name: "qa", Tier: "testing", CI: settings.CIApprove, Discover: other})
	envs, err := x.pushEnvs(ctx, tok)
	if err != nil || len(envs) != 1 || envs[0] != "dev" {
		t.Fatalf("pushEnvs = %v, %v", envs, err)
	}
	// The settings page refuses discovery with CI off; stored anyway, it
	// counts as off.
	save(settings.Environment{Name: "dev", Tier: "development", Discover: tok.ID})
	if err := x.Pushed(ctx, tok, push); !errors.Is(err, ErrNotDiscovering) {
		t.Fatalf("CI off: %v", err)
	}
	save(settings.Environment{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID})
	// Nothing to push takes no slot.
	x.pushing.Store(maxPushing)
	if err := x.Pushed(ctx, tok, nil); err != nil {
		t.Fatalf("an event with nothing to push: %v", err)
	}
	// Full: refused, so the registry retries and discovery covers the rest.
	if err := x.Pushed(ctx, tok, push); !errors.Is(err, ErrBusy) {
		t.Fatalf("over the limit: %v", err)
	}
	if x.pushing.Load() != maxPushing {
		t.Fatalf("a refused event kept its slot: %d", x.pushing.Load())
	}
	x.pushing.Store(0)
	if err := x.Pushed(ctx, tok, push); err != nil {
		t.Fatal(err)
	}
	// The slot is given back when the work ends (no hub: at once).
	deadline := time.Now().Add(5 * time.Second)
	for x.pushing.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := x.pushing.Load(); n != 0 {
		t.Fatalf("slot not released: %d", n)
	}
}

// Two builds pushed together, both newer than what runs: one intake, for
// the newer, whichever event arrived first — the order a backlog is
// replicated in is not the order they were built in.
func TestWatchReportsOnlyTheNewestOfABatch(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour)
	builtRunning, built11, built12 := t0.Add(-time.Hour), t0.Add(time.Minute), t0.Add(2*time.Minute)
	running := cand(digestA, t0)
	running.Current, running.BuiltAt = true, &builtRunning
	if err := x.PG.CI.SetDiscoveryMark(ctx, "dev", "cart", t0, []string{digestA}); err != nil {
		t.Fatal(err)
	}
	// Kargo has nothing new until the warehouse is asked to look.
	cands := []plan.Candidate{running}
	v12 := cand(digestC, t0.Add(10*time.Second))
	v12.BuiltAt = &built12
	v11 := cand(digestB, t0.Add(5*time.Second))
	v11.BuiltAt = &built11
	refreshed, looks := 0, 0
	refresh := func(context.Context, discoverJob) {
		refreshed++
		// Kargo made v12's freight after v11's; that, not the order listed, decides.
		cands = []plan.Candidate{running, v11, v12}
	}
	labels := func(plan.Candidate) (map[string]string, error) { return nil, nil }
	job := discoverJob{tok: tok, env: "dev", d: &catalog.Deployment{Service: "cart", Upstream: "site-a"}, source: SourceRegistry}
	look := func(ctx context.Context, j discoverJob) error {
		looks++
		return x.ingest(ctx, j.tok, j.source, j.env, j.d.Service, cands, labels, live{freight: running.Freight, cached: running.Freight})
	}
	x.watch(ctx, []discoverJob{job, job}, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}, refresh, look)

	if refreshed != 2 {
		t.Errorf("refreshed %d times, want once per job", refreshed)
	}
	// Both jobs are judged on the first look and not read again.
	if looks != 2 {
		t.Errorf("%d looks, want 2", looks)
	}
	in, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestC))
	if err != nil {
		t.Fatalf("the newest build is not an intake: %v", err)
	}
	if in.Status != pg.IntakeWaiting || in.TokenID != tok.ID {
		t.Errorf("intake %+v", in)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err == nil {
		t.Error("the older build of the batch became an intake too")
	}
}

// Until Kargo has the freight, or while a build waits for its build time,
// the mark stays and the service is read again — up to the last look.
func TestWatchKeepsLookingUntilTheMarkMoves(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour)
	if err := x.PG.CI.SetDiscoveryMark(ctx, "dev", "cart", t0, nil); err != nil {
		t.Fatal(err)
	}
	job := discoverJob{tok: tok, env: "dev", d: &catalog.Deployment{Service: "cart", Upstream: "site-a"}, source: SourceRegistry}
	looks := 0
	nothing := func(context.Context, discoverJob) error { looks++; return nil }
	x.watch(ctx, []discoverJob{job}, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}, func(context.Context, discoverJob) {}, nothing)
	if looks != 3 {
		t.Fatalf("%d looks with no new freight, want all 3", looks)
	}

	// The third look sees it; the rest are not needed.
	looks = 0
	moveOnThird := func(ctx context.Context, j discoverJob) error {
		looks++
		if looks == 3 {
			return x.PG.CI.SetDiscoveryMark(ctx, j.env, j.d.Service, t0.Add(time.Minute), nil)
		}
		return nil
	}
	// Waits past the third are long: returning at once is the point.
	done := make(chan struct{})
	go func() {
		defer close(done)
		x.watch(ctx, []discoverJob{job}, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond, time.Hour, time.Hour}, func(context.Context, discoverJob) {}, moveOnThird)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("still watching after every service was judged")
	}
	if looks != 3 {
		t.Fatalf("%d looks, want to stop at the third", looks)
	}

	// Cancelled: no more looks.
	looks = 0
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	x.watch(cctx, []discoverJob{job}, []time.Duration{time.Hour}, func(context.Context, discoverJob) {}, nothing)
	if looks != 0 {
		t.Fatalf("looked %d times after cancel", looks)
	}
}

func watchSetup(t *testing.T) (*Service, *pg.CIToken, discoverJob) {
	t.Helper()
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	if err := x.Settings.Save(context.Background(), x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	return x, tok, discoverJob{tok: tok, env: "dev", d: &catalog.Deployment{Service: "cart", Upstream: "site-a"}, source: SourceRegistry}
}

var threeLooks = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}

// Revoking the token, or turning discovery off, stops an event already
// being handled before its next look.
func TestWatchStopsWhenTheTokenNoLongerDiscovers(t *testing.T) {
	for name, stop := range map[string]func(*Service, *pg.CIToken) error{
		"revoked": func(x *Service, tok *pg.CIToken) error { return x.PG.CI.RevokeToken(context.Background(), tok.ID) },
		"discovery off": func(x *Service, _ *pg.CIToken) error {
			return x.Settings.Save(context.Background(), x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
				{Name: "dev", Tier: "development", CI: settings.CIApprove},
			}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			x, tok, job := watchSetup(t)
			ctx := context.Background()
			if err := x.PG.CI.SetDiscoveryMark(ctx, "dev", "cart", time.Now().Add(-time.Hour), nil); err != nil {
				t.Fatal(err)
			}
			looks := 0
			look := func(context.Context, discoverJob) error {
				looks++
				return stop(x, tok)
			}
			x.watch(ctx, []discoverJob{job}, threeLooks, func(context.Context, discoverJob) {}, look)
			if looks != 1 {
				t.Fatalf("%d looks, want none after the first", looks)
			}
		})
	}
}

// Discovery's first look at a service only sets its mark at the newest
// freight. A push must not get there first: Kargo would already hold the
// pushed build, and the mark would be set past it.
func TestWatchLeavesAServiceWithoutAMarkToDiscovery(t *testing.T) {
	x, _, job := watchSetup(t)
	refreshed, looks := 0, 0
	x.watch(context.Background(), []discoverJob{job}, threeLooks,
		func(context.Context, discoverJob) { refreshed++ },
		func(context.Context, discoverJob) error { looks++; return nil })
	if refreshed != 0 || looks != 0 {
		t.Fatalf("refreshed %d, looked %d times at a service discovery has not marked", refreshed, looks)
	}
}

// Two judges of one service never overlap, on any replica: whoever comes
// second while the first holds the lock is skipped, and comes back later.
func TestIngestLockedSkipsAServiceBeingJudged(t *testing.T) {
	x, tok, _ := watchSetup(t)
	ctx := context.Background()
	t0 := time.Now().Add(-time.Hour)
	if err := x.PG.CI.SetDiscoveryMark(ctx, "dev", "cart", t0, nil); err != nil {
		t.Fatal(err)
	}
	newer := cand(digestB, t0.Add(time.Minute))
	labels := func(plan.Candidate) (map[string]string, error) { return nil, nil }
	judge := func() error {
		return x.ingestLocked(ctx, tok, SourceRegistry, "dev", "cart", []plan.Candidate{newer}, labels, live{})
	}

	held, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = pg.TryLocked(ctx, x.PG.DB(), pg.LockClassCIService, "dev/cart", func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	if err := judge(); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err == nil {
		t.Fatal("judged while another held the service")
	}
	close(release)
	<-done

	// Too many held in this process: skipped the same way.
	x.locked.Store(maxLocked)
	if err := judge(); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err == nil {
		t.Fatal("judged over the limit")
	}
	if x.locked.Load() != maxLocked {
		t.Fatalf("a skipped judge kept its slot: %d", x.locked.Load())
	}
	x.locked.Store(0)

	if err := judge(); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err != nil {
		t.Fatalf("not judged once free: %v", err)
	}
	if n := x.locked.Load(); n != 0 {
		t.Fatalf("slot not released: %d", n)
	}
	// The audit trail says where it came from.
	entries, _, err := x.PG.Audit.List(ctx, audit.Filter{Action: "ci.intake"}, 1, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("audit = %d entries, %v", len(entries), err)
	}
	var detail struct {
		Source string `json:"source"`
	}
	if err := json.Unmarshal(entries[0].Detail, &detail); err != nil || detail.Source != SourceRegistry {
		t.Fatalf("audit source = %q, %v", detail.Source, err)
	}
}

// A read-only upstream has no Kargo Stage to release through, so neither a
// push nor discovery looks at the services on it.
func TestReadOnlyServicesAreLeftAlone(t *testing.T) {
	tok := &pg.CIToken{ID: "t"}
	ro := deployed("cart", "dev", "harbor.internal.example.com/acme/cart")
	ro.ReadOnly = true
	snap := &catalog.Snapshot{Services: []catalog.Service{
		{Name: "cart", Envs: map[string]*catalog.Deployment{"dev": ro}},
		{Name: "billing", Envs: map[string]*catalog.Deployment{"dev": deployed("billing", "dev", "harbor.internal.example.com/acme/billing")}},
	}}
	if jobs := pushJobs(snap, tok, []string{"dev"}, []Push{{Image: "registry.example.com/acme/cart", Tag: "v2"}}); len(jobs) != 0 {
		t.Errorf("push matched a read-only service: %+v", jobs)
	}
	jobs := discoverJobs(snap, "dev", tok)
	if len(jobs) != 1 || jobs[0].d.Service != "billing" {
		t.Errorf("discovery jobs = %+v, want billing only", jobs)
	}
}
