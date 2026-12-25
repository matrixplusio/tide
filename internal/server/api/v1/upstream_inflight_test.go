package v1_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"tide/internal/access"
	"tide/internal/audit"
	"tide/internal/auth"
	"tide/internal/catalog"
	"tide/internal/config"
	"tide/internal/crypto"
	"tide/internal/notify"
	"tide/internal/release"
	"tide/internal/server"
	"tide/internal/server/api/errcode"
	v1 "tide/internal/server/api/v1"
	"tide/internal/settings"
	"tide/internal/setup"
	"tide/internal/testdb"
	fake "tide/internal/testupstream"
)

// While an item executes on an upstream, that upstream can be neither removed,
// renamed nor stripped of its Kargo; every other save goes through, and so do
// these three once nothing executes there any more.
func TestAnUpstreamInUseByAnExecutingItemStays(t *testing.T) {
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
	f := fake.New(t)
	acme := settings.Upstream{Name: "acme", ArgoCDURL: f.ArgoURL, ArgoCDToken: "t0ken", KargoURL: f.KargoURL, KargoToken: "t0ken"}
	globex := acme
	globex.Name = "globex"
	renamed, stripped, moved := acme, acme, acme
	renamed.Name = "initech"
	stripped.KargoURL, stripped.KargoToken = "", settings.Masked // as the form sends it
	moved.GrafanaURL = "https://grafana.example.com"
	reset := func() {
		t.Helper()
		if err := set.Save(ctx, s, audit.System, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{acme, globex}}); err != nil {
			t.Fatal(err)
		}
	}
	reset()
	// Served by the other one, so that no environment is what refuses.
	if err := set.Save(ctx, s, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIOff, Upstream: "globex"}}}); err != nil {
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
	put := func(ups ...settings.Upstream) envelope {
		t.Helper()
		return c.do("PUT", "/api/v1/settings/upstreams", settings.Upstreams{Items: ups})
	}
	names := func() string {
		t.Helper()
		var got settings.Upstreams
		set.Invalidate()
		if err := set.Load(ctx, settings.SectionUpstreams, &got); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, u := range got.Items {
			n := u.Name
			if !u.HasKargo() {
				n += " read-only"
			}
			out = append(out, n)
		}
		return strings.Join(out, ", ")
	}

	// Two releases on acme, of kinds that keep their payload differently. The
	// second's other item has not started, on an upstream of its own.
	actor := audit.Actor{Sub: "local:alice", Name: "Alice"}
	confirmed := func(items ...release.ItemInput) *release.Release {
		t.Helper()
		r, err := s.Releases.Create(ctx, actor, release.CreateInput{Env: "dev", Reason: "in flight", Items: items})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Releases.Submit(ctx, actor, r.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Releases.Confirm(ctx, actor, r.ID, 0, time.Hour, nil); err != nil {
			t.Fatal(err)
		}
		return r
	}
	item := func(kind string, seq int, payload any) release.ItemInput {
		b, _ := json.Marshal(payload)
		return release.ItemInput{Kind: kind, Sequence: seq, Payload: b}
	}
	img := confirmed(item(release.KindImage, 1, release.ImagePayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev",
		Freight: fake.FreightB, To: release.Artifact{Digest: fake.DigestB}}))
	scale := confirmed(
		item(release.KindScale, 1, release.ScalePayload{Upstream: "acme", Service: "shop", Env: "dev", App: "shop-dev", Path: "shop/dev.yaml", From: 1, To: 2,
			Workload: release.Workload{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "acme-dev", Name: "shop"}}),
		item(release.KindScale, 2, release.ScalePayload{Upstream: "globex", Service: "till", Env: "dev", App: "till-dev", Path: "till/dev.yaml", From: 1, To: 2,
			Workload: release.Workload{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "acme-dev", Name: "till"}}))

	changes := []struct {
		name  string
		ups   []settings.Upstream
		field string
		after string
	}{
		{"removed", []settings.Upstream{globex}, "items", "globex"},
		{"renamed", []settings.Upstream{renamed, globex}, "items", "initech, globex"},
		{"Kargo address removed", []settings.Upstream{globex, stripped}, "items.1.kargoUrl", "globex, acme read-only"},
	}
	saves := func(t *testing.T) {
		for _, ch := range changes {
			t.Run(ch.name, func(t *testing.T) {
				expect(t, put(ch.ups...), errcode.OK)
				if got := names(); got != ch.after {
					t.Errorf("stored %q, want %q", got, ch.after)
				}
				reset()
			})
		}
	}
	// Confirmed, but not one item started: nothing upstream to strand.
	t.Run("nothing executing", saves)

	for _, r := range []*release.Release{img, scale} {
		if ok, err := s.Releases.StartItem(ctx, r.Items[0].ID); err != nil || !ok {
			t.Fatalf("start item: %v %v", ok, err)
		}
	}
	for _, ch := range changes {
		t.Run("executing/"+ch.name, func(t *testing.T) {
			got := put(ch.ups...)
			expect(t, got, errcode.ValidationFailed, ch.field)
			for _, want := range []string{"acme", img.ID, scale.ID, "等它们结束", "放行或中止"} {
				if !strings.Contains(string(got.Data), want) {
					t.Errorf("answer %s does not say %q", got.Data, want)
				}
			}
			if got := names(); got != "acme, globex" {
				t.Errorf("a refused save stored %q", got)
			}
		})
	}
	t.Run("executing/other changes", func(t *testing.T) {
		expect(t, put(moved, globex), errcode.OK)
		reset()
		// The one item on globex has not started.
		plain := globex
		plain.KargoURL, plain.KargoToken = "", ""
		expect(t, put(acme, plain), errcode.OK)
		reset()
	})

	for _, r := range []*release.Release{img, scale} {
		it := r.Items[0]
		it.Status = release.ItemExecuting
		if err := s.Releases.FinishItem(ctx, it, release.ItemFailed, "over"); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("over", saves)
}
