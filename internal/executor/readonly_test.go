package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/crypto"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/testdb"
	"tide/internal/upstream/kargo"
)

// A sync, restart or scale planned while its upstream had a Kargo, and run
// after the Kargo was removed: creating it passed every check, so the refusal
// has to happen here — and before anything reaches Argo CD or git.
func TestOperationsRefuseAnUpstreamThatLostItsKargo(t *testing.T) {
	var argoCalls atomic.Int32
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		argoCalls.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(argo.Close)
	s, _ := testdb.Setup(t)
	box, err := crypto.New("ZGV2LW9ubHktZW5jcnlwdGlvbi1rZXktMzItYnl0ZXM=")
	if err != nil {
		t.Fatal(err)
	}
	set := &settings.Store{PG: s, Box: box}
	ctx := context.Background()
	if err := set.Save(ctx, s, audit.System, "upstreams", &settings.Upstreams{Items: []settings.Upstream{
		{Name: "acme", ArgoCDURL: argo.URL, ArgoCDToken: "t0ken"},
	}}); err != nil {
		t.Fatal(err)
	}
	hub := &catalog.Hub{Settings: set}
	// No Kargo annotation on purpose: these are the ones that would otherwise
	// go straight to Argo CD without ever touching the missing Kargo.
	payload := []byte(`{"upstream":"acme","service":"cart","env":"dev","app":"cart-dev",
		"workloads":[{"group":"apps","version":"v1","kind":"Deployment","namespace":"acme-dev","name":"cart"}]}`)
	for _, x := range []ItemExecutor{Sync{Hub: hub}, Restart{Hub: hub}, Scale{Hub: hub, Settings: set}} {
		it := &release.Item{Kind: x.Kind(), Payload: payload}
		if err := x.Validate(ctx, it); !errors.Is(err, kargo.ErrNotConfigured) {
			t.Errorf("%s validate: %v, want ErrNotConfigured", x.Kind(), err)
		}
		if _, err := x.Execute(ctx, it); !errors.Is(err, kargo.ErrNotConfigured) {
			t.Errorf("%s execute: %v, want ErrNotConfigured", x.Kind(), err)
		}
	}
	// Decisions on a waiting canary or blue-green write to Argo CD as well,
	// the timeout's automatic abort included.
	for _, kind := range []string{release.KindSync, release.KindImage} {
		it := release.Item{Kind: kind, Payload: payload}
		for _, a := range []RolloutAction{ActionFull, ActionAbort} {
			if err := ActOnItem(ctx, hub, &release.Release{}, it, a); !errors.Is(err, kargo.ErrNotConfigured) {
				t.Errorf("%s %s on rollout: %v, want ErrNotConfigured", kind, a, err)
			}
		}
	}
	img := &release.Item{Kind: release.KindImage, Payload: payload}
	if err := (Image{Hub: hub}).Rollout(ctx, img, ActionAbort); !errors.Is(err, kargo.ErrNotConfigured) {
		t.Errorf("image rollout abort: %v, want ErrNotConfigured", err)
	}
	if n := argoCalls.Load(); n != 0 {
		t.Errorf("Argo CD was called %d times for an upstream that refuses changes", n)
	}
	// Watching a restart that was already sent only reads, so it is not
	// refused: it goes on to Argo CD (whose 404 here is not the point).
	rs := &release.Item{Kind: release.KindRestart, Payload: payload}
	if _, err := (Restart{Hub: hub}).Poll(ctx, rs); errors.Is(err, kargo.ErrNotConfigured) {
		t.Errorf("restart poll refused: %v", err)
	}
	if argoCalls.Load() == 0 {
		t.Error("restart poll never read from Argo CD")
	}
}
