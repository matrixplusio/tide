package v1_test

import (
	"context"
	"net/http"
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
	fake "tide/internal/testupstream"
)

// Clearing the Kargo address is how an upstream becomes read-only, and the
// form sends the stored token back masked or empty with it. Only a token
// actually typed without an address is a mistake.
func TestClearingTheKargoAddressDropsItsToken(t *testing.T) {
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
	cfg, _ := config.Load("")
	eng, err := server.Engine(cfg, v1.Deps{PG: s, Settings: set, Auth: a, Access: acc, Setup: su, Hub: &catalog.Hub{Settings: set, PG: s},
		Notifier: &notify.Notifier{Settings: set}}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, h: eng, cookies: map[string]*http.Cookie{}}
	expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": pw}), errcode.OK)

	f := fake.New(t)
	full := settings.Upstream{Name: "acme", ArgoCDURL: f.ArgoURL, ArgoCDToken: "t0ken", KargoURL: f.KargoURL, KargoToken: "t0ken"}
	for _, tc := range []struct {
		name, url, token string
		want             errcode.Code
		readOnly         bool
	}{
		{"masked", "", settings.Masked, errcode.OK, true},
		{"empty", "", "", errcode.OK, true},
		{"blank address", "  ", settings.Masked, errcode.OK, true},
		{"typed", "", "n3w-t0ken", errcode.ValidationFailed, false},
		{"address kept", f.KargoURL, settings.Masked, errcode.OK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := set.Save(ctx, s, audit.System, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{full}}); err != nil {
				t.Fatal(err)
			}
			up := full
			up.ArgoCDToken, up.KargoURL, up.KargoToken = settings.Masked, tc.url, tc.token
			expect(t, c.do("PUT", "/api/v1/settings/upstreams", settings.Upstreams{Items: []settings.Upstream{up}}), tc.want)
			var got settings.Upstreams
			set.Invalidate()
			if err := set.Load(ctx, settings.SectionUpstreams, &got); err != nil {
				t.Fatal(err)
			}
			u := got.Items[0]
			if u.HasKargo() == tc.readOnly || (u.KargoToken == "") != tc.readOnly || u.ArgoCDToken != "t0ken" {
				t.Errorf("stored: has Kargo %v, keeps its token %v, keeps the Argo CD token %v; want read-only %v",
					u.HasKargo(), u.KargoToken != "", u.ArgoCDToken == "t0ken", tc.readOnly)
			}
		})
	}
}
