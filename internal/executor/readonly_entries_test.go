package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tide/internal/catalog"
	"tide/internal/crypto"
	"tide/internal/plan"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/testdb"
	outside "tide/internal/testupstream"
	"tide/internal/upstream/kargo"
)

// Every way the executor can change an upstream, by the number it has in the
// list of write entries. Each runs on a writable upstream first, where it
// must send its change — or its silence afterwards would prove nothing — and
// then on one that became read-only, or was removed, where it must send none.
func TestEveryExecutorEntryRefusesAnUpstreamItMayNotWrite(t *testing.T) {
	s, _ := testdb.Setup(t)
	ctx := context.Background()
	box, err := crypto.New("ZGV2LW9ubHktZW5jcnlwdGlvbi1rZXktMzItYnl0ZXM=")
	if err != nil {
		t.Fatal(err)
	}
	set := &settings.Store{PG: s, Box: box}
	f := outside.New(t)
	if err := set.Save(ctx, s, tester, settings.SectionAppsRepo, &settings.AppsRepo{
		BaseURL: f.GitURL, Project: "acme/deploy", Branch: "main", Token: "t0ken"}); err != nil {
		t.Fatal(err)
	}
	hub := &catalog.Hub{Settings: set, PG: s}

	deploy := release.Workload{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "acme-dev", Name: "cart"}
	v1 := release.Artifact{Tag: "v1", Digest: outside.DigestA}
	v2 := release.Artifact{Tag: "v2", Digest: outside.DigestB}
	pending := []release.ResourceChange{{Group: "apps", Kind: "Deployment", Namespace: "acme-dev", Name: "cart",
		Action: release.ChangeUpdate, Truncated: true}}
	img := release.ImagePayload{Upstream: "acme", Project: "acme", Stage: "dev", Service: "cart", Env: "dev", App: "cart-dev",
		Freight: outside.FreightB, Image: outside.Image, From: &v1, To: v2, ConfigChanges: pending}
	syncP := release.SyncPayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev", Revision: "abc1234",
		Changes: pending, Workloads: []release.Workload{deploy}, Restart: true}
	restart := release.RestartPayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev", Workloads: []release.Workload{deploy}}
	scale := release.ScalePayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev", Path: "cart/dev.yaml", From: 2, To: 3, Workload: deploy}

	item := func(kind string, p any) *release.Item {
		in := input(t, kind, p)
		return &release.Item{Kind: kind, Payload: in.Payload}
	}
	// Both halves: the engine validates before it executes, and the upstream
	// may change between the two.
	execute := func(x ItemExecutor, p any) func(*testing.T, outside.State, *catalog.Clients) error {
		return func(t *testing.T, st outside.State, _ *catalog.Clients) error {
			it := item(x.Kind(), p)
			if st != outside.Writable {
				wantRefusal(t, st, x.Validate(ctx, it))
			}
			_, err := x.Execute(ctx, it)
			return err
		}
	}
	now := time.Now()
	entries := []struct {
		name string
		// run gets the clients as they were while acme was still writable:
		// what a poll already under way goes on holding.
		run func(t *testing.T, st outside.State, held *catalog.Clients) error
		// stopped at a read: Kargo is asked first and is not there, which
		// ends the poll before any change, in the client's own words.
		atRead bool
	}{
		{name: "W2 restart", run: execute(Restart{Hub: hub}, restart)},
		{name: "W3 sync", run: execute(Sync{Hub: hub}, syncP)},
		{name: "W4 scale", run: execute(Scale{Hub: hub, Settings: set}, scale)},
		{name: "W5 image", run: execute(Image{Hub: hub}, img)},
		{name: "W6 restart owed after a sync", run: func(_ *testing.T, _ outside.State, _ *catalog.Clients) error {
			it := item(release.KindSync, syncP)
			it.ExternalRef = "sync@" + now.Add(-2*time.Hour).UTC().Format(time.RFC3339) + "@abc1234"
			_, err := Sync{Hub: hub}.Poll(ctx, it)
			return err
		}},
		{name: "W7 sync after a promotion", run: func(_ *testing.T, _ outside.State, _ *catalog.Clients) error {
			it := item(release.KindImage, img)
			it.ExternalRef = "dev.promo"
			_, err := Image{Hub: hub}.Poll(ctx, it)
			return err
		}, atRead: true},
		{name: "W7 sync after a promotion, poll under way", run: func(t *testing.T, _ outside.State, held *catalog.Clients) error {
			app, err := held.ArgoCD.GetApplication(ctx, "cart-dev")
			if err != nil {
				t.Fatal(err)
			}
			_, err = Image{Hub: hub}.syncThenRollout(ctx, held, &img, app, &now)
			return err
		}},
		{name: "W8 put back after an abort, poll under way", run: func(_ *testing.T, _ outside.State, held *catalog.Clients) error {
			_, err := Image{Hub: hub}.revert(ctx, held, &img, "rollout aborted")
			return err
		}},
		{name: "W9 abort by the engine, sync", run: func(_ *testing.T, _ outside.State, _ *catalog.Clients) error {
			return Sync{Hub: hub}.Rollout(ctx, item(release.KindSync, syncP), ActionAbort)
		}},
		{name: "W9 abort by the engine, image", run: func(_ *testing.T, _ outside.State, _ *catalog.Clients) error {
			return Image{Hub: hub}.Rollout(ctx, item(release.KindImage, img), ActionAbort)
		}},
		{name: "W10 decision by a person", run: func(t *testing.T, st outside.State, _ *catalog.Clients) error {
			var last error
			for _, a := range []RolloutAction{ActionNext, ActionFull, ActionAbort} {
				last = ActOnItem(ctx, hub, &release.Release{}, *item(release.KindSync, syncP), a)
				if st != outside.Writable {
					wantRefusal(t, st, last)
				}
			}
			return last
		}},
	}
	for _, e := range entries {
		for _, st := range []outside.State{outside.Writable, outside.ReadOnly, outside.Removed} {
			t.Run(e.name+"/"+string(st), func(t *testing.T) {
				f.Use(ctx, t, set, s, outside.Writable)
				held, err := hub.Named(ctx, "acme")
				if err != nil {
					t.Fatal(err)
				}
				f.Use(ctx, t, set, s, st)
				f.Reset()
				err = e.run(t, st, held)
				writes, refreshes := f.Seen()
				if st == outside.Writable {
					if err != nil || len(writes) == 0 {
						t.Fatalf("writable upstream: err %v, writes %v; want a change sent", err, writes)
					}
					return
				}
				if e.atRead && st == outside.ReadOnly {
					if !errors.Is(err, kargo.ErrNotConfigured) {
						t.Errorf("poll = %v, want ErrNotConfigured", err)
					}
				} else {
					wantRefusal(t, st, err)
				}
				if len(writes) != 0 || refreshes != 0 {
					t.Errorf("sent %v and %d refreshes to an upstream that takes no changes", writes, refreshes)
				}
			})
		}
	}

	// The one exception: a scale already pushed to git takes effect whatever
	// the upstream has become, so its poll still asks Argo CD to look.
	for st, want := range map[outside.State]int{outside.Writable: 1, outside.ReadOnly: 1, outside.Removed: 0} {
		t.Run("R2 scale poll/"+string(st), func(t *testing.T) {
			f.Use(ctx, t, set, s, st)
			f.Reset()
			_, err := Scale{Hub: hub, Settings: set}.Poll(ctx, item(release.KindScale, scale))
			if st == outside.Removed {
				wantRefusal(t, st, err)
			} else if err != nil {
				t.Fatal(err)
			}
			if writes, refreshes := f.Seen(); len(writes) != 0 || refreshes != want {
				t.Errorf("one poll sent %v and %d refreshes, want no change and %d", writes, refreshes, want)
			}
		})
	}

	// The comparison under R1, R4 and R5.
	for st, want := range map[outside.State]int{outside.Writable: 1, outside.ReadOnly: 0} {
		t.Run("R1 comparison/"+string(st), func(t *testing.T) {
			f.Use(ctx, t, set, s, st)
			f.Reset()
			d, err := plan.DiffConfig(ctx, hub, &catalog.Deployment{Upstream: "acme", App: "cart-dev"}, true)
			if err != nil || len(d.Changes) != 1 {
				t.Fatalf("comparison = %+v, %v; want the one pending change", d, err)
			}
			if _, refreshes := f.Seen(); refreshes != want {
				t.Errorf("%d refreshes, want %d", refreshes, want)
			}
		})
	}

	// Nothing in the payload speaks for the upstream.
	t.Run("payload cannot vouch for its upstream", func(t *testing.T) {
		f.Use(ctx, t, set, s, outside.ReadOnly)
		f.Reset()
		it := &release.Item{Kind: release.KindImage, Payload: []byte(`{"upstream":"acme","project":"acme","stage":"dev","app":"cart-dev",
			"freight":"` + outside.FreightB + `","readOnly":false,"writable":true,"kargoUrl":"` + f.KargoURL + `"}`)}
		_, err := Image{Hub: hub}.Execute(ctx, it)
		wantRefusal(t, outside.ReadOnly, err)
		if writes, _ := f.Seen(); len(writes) != 0 {
			t.Errorf("sent %v", writes)
		}
	})
}

// wantRefusal: refused for the reason that holds, naming the upstream and
// nothing about where it lives.
func wantRefusal(t *testing.T, st outside.State, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("not refused")
	}
	if st == outside.ReadOnly && !errors.Is(err, kargo.ErrNotConfigured) {
		t.Errorf("refused with %v, want ErrNotConfigured", err)
	}
	if st == outside.Removed && !strings.Contains(err.Error(), "unknown upstream") {
		t.Errorf("refused with %v, want the upstream reported unknown", err)
	}
	if !strings.Contains(err.Error(), "acme") {
		t.Errorf("%q does not name the upstream", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("%q gives away an address", err)
	}
}
