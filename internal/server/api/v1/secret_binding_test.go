package v1_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"gorm.io/gorm"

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
	"tide/internal/store/pg"
	"tide/internal/testdb"
)

// site answers as whatever a setting may point at — Argo CD, Kargo, a
// registry, a git host, a webhook — and keeps what it was sent.
type site struct {
	URL string

	mu     sync.Mutex
	creds  []string // one per request, "" when it carried none
	bodies []string
	during func() // runs once, inside the next request
}

func newSite(t *testing.T) *site {
	t.Helper()
	s := &site{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cred := r.Header.Get("Private-Token") + strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if user, password, ok := r.BasicAuth(); ok {
			cred = user + ":" + password
		}
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.creds, s.bodies = append(s.creds, cred), append(s.bodies, string(body))
		during := s.during
		s.during = nil
		s.mu.Unlock()
		if during != nil {
			during()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "loggedIn": true, "username": "tide", "items": []any{},
			"permissions": map[string]any{"project_access": map[string]any{"access_level": 40}}})
	}))
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// took returns the credentials received since it was last asked.
func (s *site) took() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.creds
	s.creds, s.bodies = nil, nil
	return out
}

func (s *site) next(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.during = f
}

type bindRig struct {
	*client
	set   *settings.Store
	pg    *pg.Store
	owner *gorm.DB
}

func newBindRig(t *testing.T) *bindRig {
	t.Helper()
	s, owner := testdb.Setup(t)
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
	cfg, _ := config.Load("")
	eng, err := server.Engine(cfg, v1.Deps{PG: s, Settings: set, Auth: a, Access: acc, Setup: su, Hub: &catalog.Hub{Settings: set, PG: s},
		Notifier: &notify.Notifier{Settings: set}}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, h: eng, cookies: map[string]*http.Cookie{}}
	expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": pw}), errcode.OK)
	return &bindRig{client: c, set: set, pg: s, owner: owner}
}

// store puts v in place of whatever the section holds.
func (x *bindRig) store(t *testing.T, section string, v any) {
	t.Helper()
	if err := x.owner.Exec(`DELETE FROM settings WHERE section = ?`, section).Error; err != nil {
		t.Fatal(err)
	}
	x.set.Invalidate()
	if err := x.set.Save(context.Background(), x.pg, audit.System, section, v); err != nil {
		t.Fatal(err)
	}
}

func stored[T any](t *testing.T, x *bindRig, section string) T {
	t.Helper()
	var v T
	x.set.Invalidate()
	if err := x.set.Load(context.Background(), section, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func asJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

// audits returns the details of the entries for action, oldest first.
func (x *bindRig) audits(t *testing.T, action string) []string {
	t.Helper()
	var out []string
	if err := x.owner.Raw(`SELECT detail::text FROM audit_log WHERE action = ? ORDER BY id`, action).Scan(&out).Error; err != nil {
		t.Fatal(err)
	}
	return out
}

// The two requests that use an upstream's tokens.
var upstreamCalls = []struct{ name, method, path string }{
	{"test", "POST", "/api/v1/settings/upstreams/test"},
	{"save", "PUT", "/api/v1/settings/upstreams"},
}

func upstreamAt(name string, s *site) settings.Upstream {
	return settings.Upstream{Name: name, KargoURL: s.URL + "/kargo", KargoToken: "kargo-" + name, ArgoCDURL: s.URL + "/argocd", ArgoCDToken: "argocd-" + name,
		RegistryURL: s.URL + "/registry", RegistryUser: "robot", RegistryToken: "registry-" + name}
}

// masked is u as the form sends it back.
func masked(u settings.Upstream) settings.Upstream {
	u.KargoToken, u.ArgoCDToken, u.RegistryToken = settings.Masked, settings.Masked, settings.Masked
	return u
}

// Whoever may edit upstreams does not get to see their tokens, so a token
// nobody typed must not reach an address other than its own.
func TestStoredTokensAreNotSentToANewAddress(t *testing.T) {
	x := newBindRig(t)
	home, away := newSite(t), newSite(t)
	acme, globex := upstreamAt("acme", home), upstreamAt("globex", home)
	globex.KargoURL, globex.ArgoCDURL, globex.RegistryURL = home.URL+"/2/kargo", home.URL+"/2/argocd", home.URL+"/2/registry"
	edit := func(f func(u *settings.Upstream)) []settings.Upstream {
		u := masked(acme)
		f(&u)
		return []settings.Upstream{u, masked(globex)}
	}
	swapped := func() []settings.Upstream {
		a, g := masked(acme), masked(globex)
		a.Name, g.Name = g.Name, a.Name
		return []settings.Upstream{a, g}
	}
	all := []string{"items.0.kargoToken", "items.0.argocdToken", "items.0.registryToken"}
	for _, tc := range []struct {
		name   string
		ups    []settings.Upstream
		fields []string
	}{
		{"Kargo", edit(func(u *settings.Upstream) { u.KargoURL = away.URL }), all[:1]},
		{"Argo CD", edit(func(u *settings.Upstream) { u.ArgoCDURL = away.URL }), all[1:2]},
		{"registry", edit(func(u *settings.Upstream) { u.RegistryURL = away.URL }), all[2:]},
		{"all three", edit(func(u *settings.Upstream) { u.KargoURL, u.ArgoCDURL, u.RegistryURL = away.URL, away.URL, away.URL }), all},
		{"Kargo, token blank", edit(func(u *settings.Upstream) { u.KargoURL, u.KargoToken = away.URL, "" }), all[:1]},
		{"Argo CD, token blank", edit(func(u *settings.Upstream) { u.ArgoCDURL, u.ArgoCDToken = away.URL, "" }), all[1:2]},
		{"another spelling", edit(func(u *settings.Upstream) { u.ArgoCDURL += "/" }), all[1:2]},
		{"names swapped", swapped(), append([]string{"items.1.kargoToken", "items.1.argocdToken", "items.1.registryToken"}, all...)},
		{"a new name", edit(func(u *settings.Upstream) { u.Name = "initech" }), all},
		{"certificates no longer checked", edit(func(u *settings.Upstream) { u.InsecureTLS = true }), all},
	} {
		for _, call := range upstreamCalls {
			t.Run(tc.name+"/"+call.name, func(t *testing.T) {
				before := settings.Upstreams{Items: []settings.Upstream{acme, globex}}
				x.store(t, settings.SectionUpstreams, &before)
				saves, tests := len(x.audits(t, "settings.update")), len(x.audits(t, "settings.upstreams.test"))
				env := x.do(call.method, call.path, settings.Upstreams{Items: tc.ups})
				if n, m := home.took(), away.took(); len(n)+len(m) != 0 {
					t.Errorf("sent before being refused: %q to the old address, %q to the new one", n, m)
				}
				if got := stored[settings.Upstreams](t, x, settings.SectionUpstreams); asJSON(got) != asJSON(before) {
					t.Errorf("stored settings changed: %+v", got)
				}
				if len(x.audits(t, "settings.update")) != saves || len(x.audits(t, "settings.upstreams.test")) != tests {
					t.Error("a refused request is recorded as done")
				}
				expect(t, env, errcode.ValidationFailed, tc.fields...)
				var d struct {
					Fields []errcode.FieldError `json:"fields"`
				}
				_ = json.Unmarshal(env.Data, &d)
				if len(d.Fields) != len(tc.fields) {
					t.Errorf("refused %s, want only %q", env.Data, tc.fields)
				}
			})
		}
	}
}

// A registry may be read without signing in, so a blank token with a new
// address is no mistake: it means none.
func TestABlankRegistryTokenAtANewAddressMeansNone(t *testing.T) {
	x := newBindRig(t)
	home, away := newSite(t), newSite(t)
	acme := upstreamAt("acme", home)
	for _, call := range upstreamCalls {
		t.Run(call.name, func(t *testing.T) {
			x.store(t, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{acme}})
			u := masked(acme)
			u.RegistryURL, u.RegistryToken = away.URL, ""
			expect(t, x.do(call.method, call.path, settings.Upstreams{Items: []settings.Upstream{u}}), errcode.OK)
			if got := away.took(); !slices.Equal(got, []string{"robot:"}) {
				t.Errorf("the new address was sent %q, want one request with no password", got)
			}
			want := "registry-acme"
			if call.name == "save" {
				want = ""
			}
			if got := stored[settings.Upstreams](t, x, settings.SectionUpstreams).Items[0].RegistryToken; got != want {
				t.Errorf("stored registry token %q, want %q", got, want)
			}
		})
	}
	t.Run("address cleared", func(t *testing.T) {
		x.store(t, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{acme}})
		u := masked(acme)
		u.RegistryURL = ""
		expect(t, x.do("PUT", "/api/v1/settings/upstreams", settings.Upstreams{Items: []settings.Upstream{u}}), errcode.OK)
		got := stored[settings.Upstreams](t, x, settings.SectionUpstreams).Items[0]
		if got.RegistryToken != "" || got.ArgoCDToken != "argocd-acme" {
			t.Errorf("stored registry token %q and Argo CD token %q, want the first forgotten and the second kept", got.RegistryToken, got.ArgoCDToken)
		}
	})
}

// Everything that leaves the address alone goes on without the tokens, and a
// new address with its token typed goes through.
func TestTokensAreKeptWhileTheirAddressStays(t *testing.T) {
	x := newBindRig(t)
	home, away := newSite(t), newSite(t)
	acme := upstreamAt("acme", home)
	insecure := acme
	insecure.InsecureTLS = true
	kept := []string{"argocd-acme", "argocd-acme", "kargo-acme", "kargo-acme", "robot:registry-acme"}
	edit := func(f func(u *settings.Upstream)) settings.Upstream {
		u := masked(acme)
		f(&u)
		return u
	}
	for _, tc := range []struct {
		name       string
		from, to   settings.Upstream
		home, away []string
		tokens     string
	}{
		{"nothing changed", acme, masked(acme), kept, nil, "kargo-acme argocd-acme registry-acme"},
		{"tokens blank", acme, edit(func(u *settings.Upstream) { u.KargoToken, u.ArgoCDToken, u.RegistryToken = "", "", "" }), kept, nil, "kargo-acme argocd-acme registry-acme"},
		{"spaces around", acme, edit(func(u *settings.Upstream) { u.Name, u.ArgoCDURL = " acme ", " "+u.ArgoCDURL+" " }), kept, nil, "kargo-acme argocd-acme registry-acme"},
		{"other fields", acme, edit(func(u *settings.Upstream) {
			u.KargoExpires, u.GrafanaURL, u.RegistryUser = "2030-01-01", "https://grafana.example.com", "other"
		}), append([]string{"other:registry-acme"}, kept[:4]...), nil, "kargo-acme argocd-acme registry-acme"},
		{"certificates checked again", insecure, masked(acme), kept, nil, "kargo-acme argocd-acme registry-acme"},
		{"certificates still not checked", insecure, masked(insecure), kept, nil, "kargo-acme argocd-acme registry-acme"},
		{"typed for a new address", acme, edit(func(u *settings.Upstream) { u.ArgoCDURL, u.ArgoCDToken = away.URL, "typed" }), kept[2:], []string{"typed", "typed"}, "kargo-acme typed registry-acme"},
	} {
		for _, call := range upstreamCalls {
			t.Run(tc.name+"/"+call.name, func(t *testing.T) {
				x.store(t, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{tc.from}})
				expect(t, x.do(call.method, call.path, settings.Upstreams{Items: []settings.Upstream{tc.to}}), errcode.OK)
				got, want := home.took(), slices.Clone(tc.home)
				slices.Sort(got)
				slices.Sort(want)
				if !slices.Equal(got, want) {
					t.Errorf("the old address was sent %q, want %q", got, want)
				}
				if got := away.took(); !slices.Equal(got, tc.away) {
					t.Errorf("the new address was sent %q, want %q", got, tc.away)
				}
				if call.name == "save" {
					u := stored[settings.Upstreams](t, x, settings.SectionUpstreams).Items[0]
					if got := u.KargoToken + " " + u.ArgoCDToken + " " + u.RegistryToken; got != tc.tokens {
						t.Errorf("stored tokens %q, want %q", got, tc.tokens)
					}
				}
			})
		}
	}
}

// Checking credentials takes a while. What was stored may change meanwhile,
// and it is that which a mask stands for when the save commits.
func TestAMaskIsDecidedAgainWhenTheSaveCommits(t *testing.T) {
	x := newBindRig(t)
	home, away := newSite(t), newSite(t)
	acme := upstreamAt("acme", home)
	meanwhile := func(f func(u *settings.Upstream)) settings.Upstreams {
		u := acme
		f(&u)
		return settings.Upstreams{Items: []settings.Upstream{u}}
	}
	for _, tc := range []struct {
		name  string
		other settings.Upstreams
		token string // the Argo CD token as sent
		code  errcode.Code
	}{
		{"token replaced", meanwhile(func(u *settings.Upstream) { u.ArgoCDToken = "rotated" }), settings.Masked, errcode.OK},
		{"address moved", meanwhile(func(u *settings.Upstream) { u.ArgoCDURL, u.ArgoCDToken = away.URL, "elsewhere" }), settings.Masked, errcode.ValidationFailed},
		{"address moved, token blank", meanwhile(func(u *settings.Upstream) { u.ArgoCDURL, u.ArgoCDToken = away.URL, "elsewhere" }), "", errcode.ValidationFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x.store(t, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{acme}})
			home.next(func() {
				other := tc.other
				if err := x.set.Save(context.Background(), x.pg, audit.System, settings.SectionUpstreams, &other); err != nil {
					t.Error(err)
				}
			})
			sent := masked(acme)
			sent.ArgoCDToken = tc.token
			expect(t, x.do("PUT", "/api/v1/settings/upstreams", settings.Upstreams{Items: []settings.Upstream{sent}}), tc.code)
			if got := stored[settings.Upstreams](t, x, settings.SectionUpstreams); asJSON(got) != asJSON(tc.other) {
				t.Errorf("stored %+v, want %+v", got, tc.other)
			}
		})
	}
}

// Testing saves nothing but uses credentials, so it is written down: who,
// which upstreams and how it went, never a token.
func TestTestingUpstreamsIsAudited(t *testing.T) {
	x := newBindRig(t)
	home := newSite(t)
	down := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(down.Close)
	acme, globex := upstreamAt("acme", home), upstreamAt("globex", home)
	x.store(t, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{acme, globex}})
	globex.KargoURL, globex.KargoToken = down.URL, "typed-token"
	expect(t, x.do("POST", "/api/v1/settings/upstreams/test", settings.Upstreams{Items: []settings.Upstream{masked(acme)}}), errcode.OK)
	bad := masked(globex)
	bad.KargoToken = globex.KargoToken
	expect(t, x.do("POST", "/api/v1/settings/upstreams/test", settings.Upstreams{Items: []settings.Upstream{masked(acme), bad}}), errcode.OK)

	got := x.audits(t, "settings.upstreams.test")
	if len(got) != 2 {
		t.Fatalf("%d entries for two tests: %q", len(got), got)
	}
	for i, want := range []string{`[{"name":"acme","ok":true}]`, `[{"name":"acme","ok":true},{"name":"globex","ok":false}]`} {
		var d struct {
			Upstreams []map[string]any `json:"upstreams"`
		}
		if err := json.Unmarshal([]byte(got[i]), &d); err != nil {
			t.Fatal(err)
		}
		if asJSON(d.Upstreams) != want {
			t.Errorf("entry %d: %s, want %s", i, got[i], want)
		}
		for _, secret := range []string{"kargo-", "argocd-", "registry-", "typed-token", settings.Masked} {
			if strings.Contains(got[i], secret) {
				t.Errorf("entry %d holds a token: %s", i, got[i])
			}
		}
	}
	var by []string
	if err := x.owner.Raw(`SELECT DISTINCT actor_name FROM audit_log WHERE action = 'settings.upstreams.test'`).Scan(&by).Error; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(by, []string{"Admin"}) {
		t.Errorf("recorded as done by %q", by)
	}
}

// The repository tokens can write, so they are bound to their host as well.
func TestStoredRepositoryTokensAreNotSentToANewHost(t *testing.T) {
	x := newBindRig(t)
	home, away := newSite(t), newSite(t)
	x.store(t, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{upstreamAt("acme", home), upstreamAt("globex", home)}})
	home.took()

	pipeline := func(first, other string) *settings.PipelineRepo {
		return &settings.PipelineRepo{Provider: "gitlab", BaseURL: first, Project: "acme/pipelines", Token: "first-token",
			Others: []settings.PipelineRepo{{Provider: "gitlab", Name: "globex", BaseURL: other, Project: "globex/pipelines", Token: "other-token"}}}
	}
	apps := func(host string) *settings.AppsRepo {
		return &settings.AppsRepo{Provider: "gitlab", BaseURL: host, Project: "acme/apps", Branch: "main", Token: "apps-token"}
	}
	hide := func(v any) any {
		switch r := v.(type) {
		case *settings.PipelineRepo:
			r.Token, r.Others[0].Token = settings.Masked, settings.Masked
		case *settings.AppsRepo:
			r.Token = settings.Masked
		}
		return v
	}
	retyped := pipeline(home.URL, away.URL)
	retyped.Token, retyped.Others[0].Token = settings.Masked, "typed"
	branch := apps(home.URL)
	branch.Branch, branch.Token = "review", settings.Masked
	for _, tc := range []struct {
		name, section string
		from, to      any
		field         string // refused at; empty means saved
		home, away    []string
	}{
		{"pipelines, first", "pipeline", pipeline(home.URL, home.URL), hide(pipeline(away.URL, home.URL)), "token", nil, nil},
		{"pipelines, another", "pipeline", pipeline(home.URL, home.URL), hide(pipeline(home.URL, away.URL)), "others.0.token", nil, nil},
		{"apps", "apps", apps(home.URL), hide(apps(away.URL)), "token", nil, nil},
		{"pipelines unchanged", "pipeline", pipeline(home.URL, home.URL), hide(pipeline(home.URL, home.URL)), "",
			[]string{"first-token", "first-token", "other-token", "other-token"}, nil},
		{"pipelines, typed", "pipeline", pipeline(home.URL, home.URL), retyped, "", []string{"first-token", "first-token"}, []string{"typed", "typed"}},
		{"apps, another branch", "apps", apps(home.URL), branch, "", []string{"apps-token", "apps-token"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x.store(t, tc.section, tc.from)
			before := len(x.audits(t, "settings.update"))
			env := x.do("PUT", "/api/v1/settings/"+tc.section, tc.to)
			if h, a := home.took(), away.took(); !slices.Equal(h, tc.home) || !slices.Equal(a, tc.away) {
				t.Errorf("sent %q to the old host and %q to the new one, want %q and %q", h, a, tc.home, tc.away)
			}
			if tc.field == "" {
				expect(t, env, errcode.OK)
				return
			}
			if len(x.audits(t, "settings.update")) != before {
				t.Error("saved all the same")
			}
			expect(t, env, errcode.ValidationFailed, tc.field)
		})
	}
}

func TestTheClientSecretStaysWithItsIssuer(t *testing.T) {
	x := newBindRig(t)
	sso := func(issuer, secret string) *settings.OIDC {
		return &settings.OIDC{Issuer: issuer, ClientID: "tide", ClientSecret: secret, RedirectURL: "https://tide.example.com/api/v1/auth/sso/callback"}
	}
	const old, moved = "https://sso.example.com", "https://sso.example.org"
	for _, tc := range []struct {
		name string
		to   *settings.OIDC
		code errcode.Code
		want string
	}{
		{"new issuer, masked", sso(moved, settings.Masked), errcode.ValidationFailed, "s3cret"},
		{"new issuer, blank", sso(moved, ""), errcode.OK, ""},
		{"new issuer, typed", sso(moved, "typed"), errcode.OK, "typed"},
		{"same issuer, masked", sso(old, settings.Masked), errcode.OK, "s3cret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x.store(t, settings.SectionOIDC, sso(old, "s3cret"))
			env := x.do("PUT", "/api/v1/settings/oidc", tc.to)
			if got := stored[settings.OIDC](t, x, settings.SectionOIDC).ClientSecret; got != tc.want {
				t.Errorf("stored secret %q, want %q", got, tc.want)
			}
			if tc.code == errcode.ValidationFailed {
				expect(t, env, tc.code, "clientSecret")
				return
			}
			expect(t, env, tc.code)
		})
	}
}

func TestASigningSecretStaysWithItsChannel(t *testing.T) {
	x := newBindRig(t)
	home, away := newSite(t), newSite(t)
	lark := func(name, url, secret string) settings.Channel {
		return settings.Channel{Name: name, Kind: "lark", URL: url, Secret: secret, Enabled: true}
	}
	const keep = settings.Masked
	for _, tc := range []struct {
		name       string
		to         settings.Channel
		field      string // refused at; empty means accepted
		home, away int
		want       string // stored secret after saving
	}{
		{"new address", lark("ops", away.URL, keep), "secret", 0, 0, "s3cret"},
		{"new address, secret blank", lark("ops", away.URL, ""), "", 0, 1, ""},
		{"new address, secret typed", lark("ops", away.URL, "typed"), "", 0, 1, "typed"},
		{"nothing changed", lark("ops", keep, keep), "", 1, 0, "s3cret"},
		{"a new name", lark("dev", home.URL, keep), "secret", 0, 0, "s3cret"},
		{"a new name, address masked", lark("dev", keep, "typed"), "url", 0, 0, "s3cret"},
		{"another kind", settings.Channel{Name: "ops", Kind: "teams", URL: keep, Enabled: true}, "url", 0, 0, "s3cret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x.store(t, settings.SectionNotify, &settings.Notify{Channels: []settings.Channel{lark("ops", home.URL, "s3cret")}})
			env := x.do("POST", "/api/v1/settings/notify/test", map[string]any{"channel": tc.to})
			if h, a := len(home.took()), len(away.took()); h != tc.home || a != tc.away {
				t.Errorf("testing sent %d to the old address and %d to the new one, want %d and %d", h, a, tc.home, tc.away)
			}
			save := x.do("PUT", "/api/v1/settings/notify", settings.Notify{Channels: []settings.Channel{tc.to}, Rules: []settings.NotifyRule{}})
			if got := stored[settings.Notify](t, x, settings.SectionNotify).Channels[0].Secret; got != tc.want {
				t.Errorf("stored secret %q, want %q", got, tc.want)
			}
			if tc.field == "" {
				expect(t, env, errcode.OK)
				expect(t, save, errcode.OK)
				return
			}
			expect(t, env, errcode.ValidationFailed, "channel."+tc.field)
			expect(t, save, errcode.ValidationFailed, "channels.0."+tc.field)
		})
	}
}
