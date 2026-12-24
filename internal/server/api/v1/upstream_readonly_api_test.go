package v1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tide/internal/access"
	"tide/internal/audit"
	"tide/internal/auth"
	"tide/internal/catalog"
	"tide/internal/config"
	"tide/internal/crypto"
	"tide/internal/notify"
	"tide/internal/server"
	"tide/internal/server/api/errcode"
	v1 "tide/internal/server/api/v1"
	"tide/internal/settings"
	"tide/internal/setup"
	"tide/internal/testdb"
)

// An upstream saved with Argo CD alone, end to end: its services are listed
// and marked read-only, and every kind of release on them is refused with
// "not managed by Kargo" before anything is planned.
func TestReadOnlyUpstreamListsButRefusesReleases(t *testing.T) {
	argo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/applications":
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"cart-dev","annotations":{"kargo.akuity.io/authorized-stage":"acme:dev"}},
				"spec":{"destination":{"namespace":"acme-dev"}},"status":{"resources":[{"kind":"Deployment","name":"cart"}],"health":{"status":"Healthy"}}}]}`))
		case "/api/version":
			_, _ = w.Write([]byte(`{"Version":"v3.6.7"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(argo.Close)

	s, _ := testdb.Setup(t)
	ctx := context.Background()
	box, _ := crypto.New("ZGV2LW9ubHktZW5jcnlwdGlvbi1rZXktMzItYnl0ZXM=")
	set := &settings.Store{PG: s, Box: box}
	acc := &access.Service{PG: s, Settings: set}
	a := &auth.Service{PG: s, Settings: set, Box: box, Access: acc, Captcha: fixedCaptcha{}}
	su := &setup.Service{PG: s, Settings: set, Auth: a}
	if err := su.Init(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := su.CreateAdmin(ctx, setup.AdminInput{Username: "admin", Name: "Admin", Password: pw, ConfirmPassword: pw}); err != nil {
		t.Fatal(err)
	}
	// Saved first with a Kargo, then with its address cleared and the stored
	// token coming back masked, the way the settings form sends it: the old
	// Kargo token must not stay behind.
	if err := set.Save(ctx, s, audit.System, "upstreams", &settings.Upstreams{Items: []settings.Upstream{
		{Name: "acme", KargoURL: "https://kargo.example.com", KargoToken: "old-t0ken", ArgoCDURL: argo.URL, ArgoCDToken: "t0ken"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := set.Save(ctx, s, audit.System, "upstreams", &settings.Upstreams{Items: []settings.Upstream{
		{Name: "acme", KargoToken: settings.Masked, ArgoCDURL: argo.URL, ArgoCDToken: settings.Masked},
	}}); err != nil {
		t.Fatal(err)
	}
	var stored settings.Upstreams
	set.Invalidate()
	if err := set.Load(ctx, settings.SectionUpstreams, &stored); err != nil {
		t.Fatal(err)
	}
	if u := stored.Items[0]; u.KargoToken != "" || u.ArgoCDToken != "t0ken" {
		t.Fatalf("after clearing Kargo: kargo token kept=%v, argocd token kept=%v; want only the Argo CD one", u.KargoToken != "", u.ArgoCDToken == "t0ken")
	}
	if err := set.Save(ctx, s, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", Upstream: "acme"},
	}}); err != nil {
		t.Fatal(err)
	}
	cfg, _ := config.Load("")
	eng, err := server.Engine(cfg, v1.Deps{PG: s, Settings: set, Auth: a, Access: acc, Setup: su, Hub: &catalog.Hub{Settings: set},
		Notifier: &notify.Notifier{Settings: set}}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, h: eng, cookies: map[string]*http.Cookie{}}
	expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": pw}), errcode.OK)

	env := c.do("GET", "/api/v1/services", nil)
	expect(t, env, errcode.OK)
	var list struct {
		Services []struct {
			Name string `json:"name"`
			Envs map[string]struct {
				ReadOnly bool `json:"readOnly"`
			} `json:"envs"`
		} `json:"services"`
		Upstreams []struct {
			KargoConfigured bool   `json:"kargoConfigured"`
			KargoError      string `json:"kargoError"`
		} `json:"upstreams"`
	}
	if err := json.Unmarshal(env.Data, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Services) != 1 || list.Services[0].Name != "cart" || !list.Services[0].Envs["dev"].ReadOnly {
		t.Fatalf("services: %s", env.Data)
	}
	if len(list.Upstreams) != 1 || list.Upstreams[0].KargoConfigured || list.Upstreams[0].KargoError != "" {
		t.Fatalf("upstream status: %s", env.Data)
	}

	for _, item := range []map[string]any{
		{"service": "cart", "freight": strings.Repeat("a", 40)},
		{"kind": "restart", "service": "cart"},
		{"kind": "sync", "service": "cart"},
	} {
		got := c.do("POST", "/api/v1/releases", map[string]any{"env": "dev", "jiraTicket": "OPS-1", "reason": "fix it", "items": []any{item}})
		expect(t, got, errcode.NotManagedByKargo)
		if !strings.Contains(got.Msg, "acme") {
			t.Errorf("%v: message %q does not name the upstream", item, got.Msg)
		}
	}
	scale := 2
	got := c.do("POST", "/api/v1/releases", map[string]any{"env": "dev", "jiraTicket": "OPS-1", "reason": "fix it", "items": []any{
		map[string]any{"kind": "scale", "service": "cart", "replicas": scale}}})
	expect(t, got, errcode.NotManagedByKargo)
	expect(t, c.do("GET", "/api/v1/services/cart/envs/dev/candidates", nil), errcode.NotManagedByKargo)
	expect(t, c.do("POST", "/api/v1/services/cart/envs/dev/bluegreen/end", map[string]any{}), errcode.NotManagedByKargo)
	expect(t, c.do("POST", "/api/v1/services/cart/envs/dev/rollback", map[string]any{"digest": "sha256:" + strings.Repeat("a", 64)}), errcode.NotManagedByKargo)
	// No pipeline repository is configured either; read-only is the reason
	// given, because it is the one that holds whatever else is fixed.
	got = c.do("POST", "/api/v1/kargo/push", map[string]any{"upstream": "acme"})
	expect(t, got, errcode.NotManagedByKargo)
	if !strings.Contains(got.Msg, "acme") {
		t.Errorf("kargo push refusal %q does not name the upstream", got.Msg)
	}
}
