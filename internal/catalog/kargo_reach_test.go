package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tide/internal/settings"
	"tide/internal/upstream/kargo"
)

// fakeKargo answers the way Kargo v1.12.7 does: 405 to the GetVersionInfo RPC,
// while the REST routes work — or, with projectsCode, refuse.
func fakeKargo(t *testing.T, projectsCode, stagesCode int) *Clients {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "KargoService/GetVersionInfo"):
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		case r.URL.Path == "/v1beta1/projects":
			w.WriteHeader(projectsCode)
			_, _ = w.Write([]byte(`{"items":[]}`))
		case strings.HasSuffix(r.URL.Path, "/stages"):
			w.WriteHeader(stagesCode)
			_, _ = w.Write([]byte(`{"items":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return &Clients{Name: "acme", Kargo: kargo.New(srv.URL, "t0ken", false)}
}

func TestKargoIsUsableWithoutItsVersion(t *testing.T) {
	ctx := context.Background()
	c := fakeKargo(t, http.StatusOK, http.StatusOK)
	_, verr := c.Kargo.GetVersionInfo(ctx)
	if verr == nil {
		t.Fatal("the fake should refuse GetVersionInfo")
	}

	// Listing projects works: usable, and no error left over from the version.
	if ok, why := kargoReachable(ctx, c, nil, verr.Error()); !ok || why != "" {
		t.Errorf("projects listable: ok=%v error=%q, want usable with no error", ok, why)
	}

	// A project-scoped token cannot list projects but can read its stages.
	c = fakeKargo(t, http.StatusForbidden, http.StatusOK)
	if ok, why := kargoReachable(ctx, c, map[string]bool{"shop": true, "base": true}, verr.Error()); !ok || why != "" {
		t.Errorf("stages readable: ok=%v error=%q, want usable", ok, why)
	}
}

func TestKargoThatAnswersNothingIsStillDown(t *testing.T) {
	ctx := context.Background()
	c := fakeKargo(t, http.StatusUnauthorized, http.StatusUnauthorized)
	ok, why := kargoReachable(ctx, c, map[string]bool{"shop": true}, "version: 405")
	if ok {
		t.Fatal("a Kargo refusing every route was taken as usable")
	}
	// The REST refusal says what to fix (the token); the 405 would not.
	if !strings.Contains(why, "401") {
		t.Errorf("error %q should be the REST route's, not the version call's", why)
	}

	// No project to try and projects not listable: down.
	c = fakeKargo(t, http.StatusForbidden, http.StatusOK)
	if ok, _ := kargoReachable(ctx, c, nil, "version: 405"); ok {
		t.Error("nothing could be read, yet Kargo was taken as usable")
	}
}

// An upstream saved with Argo CD alone is read-only: its services are listed
// and marked so, nothing asks a Kargo, and the missing Kargo is not reported
// as one that is down.
func TestAnUpstreamWithoutKargoIsListedReadOnly(t *testing.T) {
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/applications":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"cart-dev","annotations":{"kargo.akuity.io/authorized-stage":"acme:dev"}},
				"spec":{"destination":{"namespace":"acme-dev"}},"status":{"resources":[{"kind":"Deployment","name":"cart"}]}}]}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"Version":"v3.6.7"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(argo.Close)
	c := Build(settings.Upstream{Name: "acme", ArgoCDURL: argo.URL, ArgoCDToken: "t0ken"}, []string{"dev"})
	if c.Kargo.Configured() {
		t.Fatal("no Kargo address, yet the client says it has one")
	}
	h := &Hub{}
	st, deps := h.buildUpstream(context.Background(), c, settings.DefaultCatalog())
	if st.KargoConfigured || st.KargoOK || st.KargoError != "" {
		t.Errorf("status: configured=%v ok=%v error=%q, want not configured and no error", st.KargoConfigured, st.KargoOK, st.KargoError)
	}
	if !st.ArgoCDOK || len(deps) != 1 {
		t.Fatalf("argocd ok=%v deployments=%d stats=%+v, want the one Application listed", st.ArgoCDOK, len(deps), st.Catalog)
	}
	if !deps[0].ReadOnly {
		t.Errorf("deployment on an upstream without Kargo is not marked read-only: %+v", deps[0].Deployment)
	}
	if _, err := c.Kargo.ListProjects(context.Background()); !errors.Is(err, kargo.ErrNotConfigured) {
		t.Errorf("calling the missing Kargo: %v, want ErrNotConfigured", err)
	}
}
