package v1

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"tide/internal/catalog"
	"tide/internal/plan"
	"tide/internal/server/api/errcode"
	"tide/internal/settings"
	"tide/internal/upstream/kargo"
	"tide/internal/validate"
)

// fakeToken stands in for any credential; only its presence matters here.
const fakeToken = "t0ken"

func upstreamFields(u settings.Upstream) []string {
	var got []string
	validateUpstreams(&settings.Upstreams{Items: []settings.Upstream{u}}, settings.Environments{}, func(e *validate.FieldError) {
		if e != nil {
			got = append(got, e.Field)
		}
	})
	return got
}

// Kargo is optional — an upstream without it is read-only — but its address
// and token go together, and Argo CD stays required.
func TestKargoIsOptionalButNotHalfFilled(t *testing.T) {
	argo := settings.Upstream{Name: "acme", ArgoCDURL: "https://argocd.example.com", ArgoCDToken: fakeToken}

	if got := upstreamFields(argo); len(got) != 0 {
		t.Errorf("Argo CD alone: %v, want accepted as read-only", got)
	}

	both := argo
	both.KargoURL = "https://kargo.example.com"
	both.KargoToken = fakeToken
	if got := upstreamFields(both); len(got) != 0 {
		t.Errorf("both: %v, want accepted", got)
	}

	noToken := argo
	noToken.KargoURL = "https://kargo.example.com"
	if got := upstreamFields(noToken); !slices.Equal(got, []string{"items.0.kargoToken"}) {
		t.Errorf("address without token: %v, want kargoToken required", got)
	}

	noURL := argo
	noURL.KargoToken = fakeToken
	if got := upstreamFields(noURL); !slices.Equal(got, []string{"items.0.kargoUrl"}) {
		t.Errorf("token without address: %v, want kargoUrl required", got)
	}

	// The stored token coming back masked after its address was cleared is
	// the form, not a person, and is dropped on save.
	cleared := argo
	cleared.KargoToken = settings.Masked
	if got := upstreamFields(cleared); len(got) != 0 {
		t.Errorf("masked token, no address: %v, want accepted", got)
	}

	noArgo := both
	noArgo.ArgoCDURL, noArgo.ArgoCDToken = "", ""
	if got := upstreamFields(noArgo); !slices.Equal(got, []string{"items.0.argocdUrl", "items.0.argocdToken"}) {
		t.Errorf("Kargo alone: %v, want Argo CD still required", got)
	}
}

// Everything that would go to a Kargo on a read-only upstream stops before
// it, with the code a client already knows for "not managed by Kargo".
func TestReadOnlyDeploymentsRefuseKargoWork(t *testing.T) {
	ctx := context.Background()
	d := &catalog.Deployment{Service: "cart", Env: "dev", Upstream: "acme", KargoProject: "acme", KargoStage: "dev", ReadOnly: true}

	if _, err := plan.List(ctx, nil, d, nil, false); !errors.Is(err, kargo.ErrNotConfigured) {
		t.Errorf("candidates: %v, want ErrNotConfigured", err)
	}
	if _, err := (&API{}).endOne(ctx, d); !errors.Is(err, kargo.ErrNotConfigured) {
		t.Errorf("ending a blue-green window: %v, want ErrNotConfigured", err)
	}
	if e := mapDomainError(kargo.ErrNotConfigured); e.Code != errcode.NotManagedByKargo {
		t.Errorf("mapped to %d, want %d", e.Code, errcode.NotManagedByKargo)
	}
}

// Testing a read-only upstream checks its Argo CD and nothing else: a Kargo
// that was left out on purpose is not a failed check.
func TestTestingAReadOnlyUpstreamSkipsKargo(t *testing.T) {
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/session/userinfo":
			_, _ = w.Write([]byte(`{"loggedIn":true,"username":"tide"}`))
		case "/api/v1/applications":
			_, _ = w.Write([]byte(`{"items":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(argo.Close)
	res := testUpstream(context.Background(), settings.Upstream{Name: "acme", ArgoCDURL: argo.URL, ArgoCDToken: fakeToken})
	var names []string
	for _, c := range res.Checks {
		names = append(names, c.Name)
		if !c.OK {
			t.Errorf("check %s failed: %s", c.Name, c.Detail)
		}
	}
	if !slices.Equal(names, []string{"argocd token", "argocd applications"}) {
		t.Errorf("checks = %v, want the two Argo CD ones only", names)
	}
}
