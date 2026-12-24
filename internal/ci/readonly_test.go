package ci

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/settings"
	"tide/internal/store/pg"
	"tide/internal/upstream/kargo"
)

// A build reported for a service on a read-only upstream is refused before
// anything is asked of a Kargo that is not there, and says why.
func TestCIRefusesAServiceOnAReadOnlyUpstream(t *testing.T) {
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/applications" {
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"cart-dev","annotations":{"kargo.akuity.io/authorized-stage":"acme:dev"}},
				"spec":{"destination":{"namespace":"acme-dev"}},"status":{"resources":[{"kind":"Deployment","name":"cart"}]}}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(argo.Close)
	x, _ := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "upstreams", &settings.Upstreams{Items: []settings.Upstream{
		{Name: "acme", ArgoCDURL: argo.URL, ArgoCDToken: "t0ken"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Upstream: "acme"},
	}}); err != nil {
		t.Fatal(err)
	}
	_, err := x.release(ctx, pg.CIIntake{Service: "cart", Env: "dev", Digest: "sha256:" + strings.Repeat("b", 64), Reason: "fix checkout"})
	// Refused up front, naming what was refused — not by whatever Kargo
	// call further down happened to hit the client's floor first.
	if !errors.Is(err, kargo.ErrNotConfigured) || !strings.Contains(err.Error(), "cart → dev") {
		t.Fatalf("release: %v, want ErrNotConfigured naming cart → dev", err)
	}
	snap, err := x.Hub.Snapshot(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if msg := strandedReason(snap, "cart", "dev", ""); !strings.Contains(msg, "acme") {
		t.Errorf("stranded message %q does not name the read-only upstream", msg)
	}
}
