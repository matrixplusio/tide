package v1_test

import (
	"context"
	"encoding/json"
	"fmt"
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
	"tide/internal/i18n"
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

// Every endpoint that can change an upstream, by the number it has in the
// list of write entries, asked by an administrator: what refuses here is the
// state of the upstream, not a permission. The writable run shows that the
// same request does get through when it may.
func TestEveryEndpointRefusesAnUpstreamItMayNotWrite(t *testing.T) {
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
	if err := set.Save(ctx, s, audit.System, settings.SectionPipelineRepo, &settings.PipelineRepo{
		BaseURL: f.GitURL, Project: "acme/pipelines", Branch: "main", Token: "t0ken"}); err != nil {
		t.Fatal(err)
	}
	hub := &catalog.Hub{Settings: set, PG: s}
	cfg, _ := config.Load("")
	eng, err := server.Engine(cfg, v1.Deps{PG: s, Settings: set, Auth: a, Access: acc, Setup: su, Hub: hub,
		Notifier: &notify.Notifier{Settings: set}}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, h: eng, cookies: map[string]*http.Cookie{}}
	expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": pw}), errcode.OK)

	admin := audit.Actor{Sub: auth.LocalSub("admin"), Name: "Admin"}
	made := 0
	// executing makes a release of the administrator's whose one item waits
	// for a decision.
	executing := func(t *testing.T) (id string, item int64) {
		t.Helper()
		made++
		payload, _ := json.Marshal(release.SyncPayload{Upstream: "acme", Service: fmt.Sprintf("cart-%d", made), Env: "dev", App: "cart-dev", Revision: "abc1234",
			Changes: []release.ResourceChange{{Kind: "ConfigMap", Namespace: "acme-dev", Name: "cart", Action: release.ChangeUpdate}}})
		r, err := s.Releases.Create(ctx, admin, release.CreateInput{Env: "dev", Reason: "decide", Items: []release.ItemInput{
			{Kind: release.KindSync, Sequence: 1, Payload: payload}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Releases.Submit(ctx, admin, r.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Releases.Confirm(ctx, admin, r.ID, 0, time.Hour, nil); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.Releases.StartItem(ctx, r.Items[0].ID); err != nil || !ok {
			t.Fatalf("start item: %v %v", ok, err)
		}
		if err := s.Releases.MarkExecuted(ctx, r.Items[0], "sync@"+time.Now().UTC().Format(time.RFC3339)+"@abc1234"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Releases.MarkPaused(ctx, r.Items[0].ID, time.Now()); err != nil {
			t.Fatal(err)
		}
		return r.ID, r.Items[0].ID
	}
	shipped := func(t *testing.T) (id string, item int64) {
		t.Helper()
		payload, _ := json.Marshal(release.ImagePayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev",
			Freight: fake.FreightB, To: release.Artifact{Digest: fake.DigestB}})
		r, err := s.Releases.Create(ctx, admin, release.CreateInput{Env: "dev", Reason: "ship", Items: []release.ItemInput{
			{Kind: release.KindImage, Sequence: 1, Payload: payload}}})
		if err != nil {
			t.Fatal(err)
		}
		return r.ID, r.Items[0].ID
	}
	create := func(item map[string]any) func(*testing.T) envelope {
		return func(*testing.T) envelope {
			return c.do("POST", "/api/v1/releases", map[string]any{"env": "dev", "jiraTicket": "OPS-1", "reason": "fix it", "items": []any{item}})
		}
	}
	use := func(t *testing.T, st fake.State) {
		t.Helper()
		f.Use(ctx, t, set, s, st)
		// Built now: a page asking right after a change is otherwise answered
		// from the catalog before it.
		if _, err := hub.Snapshot(ctx, true); err != nil {
			t.Fatal(err)
		}
		f.Reset()
	}
	const cart = "/api/v1/services/cart/envs/dev"
	entries := []struct {
		name string
		do   func(t *testing.T) envelope
		// plans: changes nothing upstream itself, so its writable run has no
		// change to show.
		plans bool
	}{
		{name: "W1 create image", do: create(map[string]any{"service": "cart", "freight": fake.FreightA}), plans: true},
		{name: "W1 create restart", do: create(map[string]any{"kind": "restart", "service": "cart"}), plans: true},
		{name: "W1 create sync", do: create(map[string]any{"kind": "sync", "service": "cart"}), plans: true},
		{name: "W1 create scale", do: create(map[string]any{"kind": "scale", "service": "cart", "replicas": 3}), plans: true},
		{name: "W10 decide one", do: func(t *testing.T) envelope {
			id, item := executing(t)
			return c.do("POST", fmt.Sprintf("/api/v1/releases/%s/items/%d/rollout", id, item), map[string]any{"action": "abort"})
		}},
		{name: "W10 decide all", do: func(t *testing.T) envelope {
			id, item := executing(t)
			return c.do("POST", "/api/v1/releases/"+id+"/rollout", map[string]any{"action": "abort", "items": []int64{item}})
		}},
		{name: "W11 end one window", do: func(*testing.T) envelope {
			return c.do("POST", cart+"/bluegreen/end", map[string]any{})
		}},
		{name: "W11 end a release's windows", do: func(t *testing.T) envelope {
			id, item := shipped(t)
			return c.do("POST", "/api/v1/releases/"+id+"/bluegreen/end", map[string]any{"items": []int64{item}})
		}},
		{name: "W12 roll back", do: func(*testing.T) envelope {
			return c.do("POST", cart+"/rollback", map[string]any{"digest": fake.DigestA})
		}, plans: true},
		{name: "W13 push pipelines", do: func(*testing.T) envelope {
			return c.do("POST", "/api/v1/kargo/push", map[string]any{"upstream": "acme"})
		}},
	}
	// refusal is why nothing was done: the answer's own message, or for a
	// batch, which answers item by item, the item's.
	refusal := func(env envelope) string {
		if env.Code != errcode.OK {
			return env.Msg
		}
		var d struct {
			Results []struct {
				OK    bool   `json:"ok"`
				Error string `json:"error"`
			} `json:"results"`
		}
		if json.Unmarshal(env.Data, &d) != nil || len(d.Results) != 1 || d.Results[0].OK {
			return ""
		}
		return d.Results[0].Error
	}
	internal := errcode.New(errcode.Internal, "").Text(i18n.Default)
	for _, e := range entries {
		for _, st := range []fake.State{fake.Writable, fake.ReadOnly, fake.Removed} {
			t.Run(e.name+"/"+string(st), func(t *testing.T) {
				use(t, st)
				env := e.do(t)
				writes, refreshes := f.Seen()
				why := refusal(env)
				t.Logf("code %d: %s", env.Code, why)
				if st == fake.Writable {
					if !e.plans && (why != "" || len(writes) == 0) {
						t.Fatalf("writable upstream: %q, writes %v; want a change sent", why, writes)
					}
					if env.Code == errcode.NotManagedByKargo {
						t.Errorf("a writable upstream was refused as read-only: %s", env.Msg)
					}
					return
				}
				if why == "" {
					t.Fatalf("not refused: %d %s", env.Code, env.Data)
				}
				if st == fake.ReadOnly && env.Code != errcode.OK && env.Code != errcode.NotManagedByKargo {
					t.Errorf("code %d (%s), want %d", env.Code, env.Msg, errcode.NotManagedByKargo)
				}
				if env.Code == errcode.Internal || why == internal {
					t.Errorf("%q does not say what is missing", why)
				}
				if st == fake.Removed && strings.HasPrefix(e.name, "W10") && !strings.Contains(why, "acme") {
					t.Errorf("%q does not name the upstream", why)
				}
				if strings.Contains(why+string(env.Data), "127.0.0.1") {
					t.Errorf("the refusal gives away an address: %s %s", why, env.Data)
				}
				if len(writes) != 0 || refreshes != 0 {
					t.Errorf("sent %v and %d refreshes to an upstream that takes no changes", writes, refreshes)
				}
			})
		}
	}

	// Comparing is reading, so it is answered; only the refresh is dropped.
	// What else the request says about the upstream changes nothing.
	for _, x := range []struct {
		st        fake.State
		query     string
		refreshes int
	}{
		{fake.Writable, "?refresh=true", 1},
		{fake.ReadOnly, "?refresh=true", 0},
		{fake.ReadOnly, "?refresh=true&readOnly=false&upstream=globex", 0},
		{fake.Removed, "?refresh=true", 0},
	} {
		t.Run("R1 compare/"+string(x.st)+x.query, func(t *testing.T) {
			use(t, x.st)
			env := c.do("GET", cart+"/config-diff"+x.query, nil)
			if x.st == fake.Removed {
				if env.Code == errcode.OK {
					t.Errorf("answered for a service that is not there: %s", env.Data)
				}
			} else {
				expect(t, env, errcode.OK)
				var d struct {
					Changes []json.RawMessage `json:"changes"`
				}
				if err := json.Unmarshal(env.Data, &d); err != nil || len(d.Changes) != 1 {
					t.Errorf("comparison %s, want the one pending change", env.Data)
				}
			}
			if writes, refreshes := f.Seen(); len(writes) != 0 || refreshes != x.refreshes {
				t.Errorf("sent %v and %d refreshes, want none and %d", writes, refreshes, x.refreshes)
			}
		})
	}

	t.Run("a body cannot vouch for its upstream", func(t *testing.T) {
		use(t, fake.ReadOnly)
		for path, body := range map[string]string{
			"/api/v1/releases":   `{"env":"dev","jiraTicket":"OPS-1","reason":"fix it","items":[{"kind":"restart","service":"cart","readOnly":false}]}`,
			"/api/v1/kargo/push": `{"upstream":"acme","readOnly":false,"kargoConfigured":true}`,
			cart + "/rollback":   `{"digest":"` + fake.DigestA + `","readOnly":false}`,
		} {
			if env := c.do("POST", path, body); env.Code == errcode.OK {
				t.Errorf("%s: accepted %s", path, body)
			}
		}
		if writes, _ := f.Seen(); len(writes) != 0 {
			t.Errorf("sent %v", writes)
		}
	})
}
