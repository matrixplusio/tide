package v1_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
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

// Once a request's time is up nothing more is sent upstream, and the answer
// and the audit log say how far it got.
func TestARequestPastItsLimitSendsNothingMore(t *testing.T) {
	const limit, stalled = time.Second, 1500 * time.Millisecond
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
	f.Use(ctx, t, set, s, fake.Writable)
	cfg, _ := config.Load("")
	eng, err := server.Engine(cfg, v1.Deps{PG: s, Settings: set, Auth: a, Access: acc, Setup: su, Hub: &catalog.Hub{Settings: set, PG: s},
		Notifier: &notify.Notifier{Settings: set}}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, h: eng, cookies: map[string]*http.Cookie{}}
	expect(t, c.do("POST", "/api/v1/auth/login", map[string]string{"username": "admin", "password": pw}), errcode.OK)
	v1.Limits(t, limit, limit)

	admin := audit.Actor{Sub: auth.LocalSub("admin"), Name: "Admin"}
	made := 0
	// waiting is a release of n items that all wait for a decision.
	waiting := func(t *testing.T, n int) (id string, items []int64) {
		t.Helper()
		var in []release.ItemInput
		for range n {
			made++
			payload, _ := json.Marshal(release.SyncPayload{Upstream: "acme", Service: fmt.Sprintf("cart-%d", made), Env: "dev", App: "cart-dev", Revision: "abc1234",
				Changes: []release.ResourceChange{{Kind: "ConfigMap", Namespace: "acme-dev", Name: "cart", Action: release.ChangeUpdate}}})
			in = append(in, release.ItemInput{Kind: release.KindSync, Sequence: 1, Payload: payload})
		}
		r, err := s.Releases.Create(ctx, admin, release.CreateInput{Env: "dev", Reason: "decide", Items: in})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Releases.Submit(ctx, admin, r.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Releases.Confirm(ctx, admin, r.ID, 0, time.Hour, nil); err != nil {
			t.Fatal(err)
		}
		for _, it := range r.Items {
			if ok, err := s.Releases.StartItem(ctx, it.ID); err != nil || !ok {
				t.Fatalf("start item: %v %v", ok, err)
			}
			if err := s.Releases.MarkExecuted(ctx, it, "sync@"+time.Now().UTC().Format(time.RFC3339)+"@abc1234"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Releases.MarkPaused(ctx, it.ID, time.Now()); err != nil {
				t.Fatal(err)
			}
			items = append(items, it.ID)
		}
		return r.ID, items
	}
	one := func(t *testing.T) envelope {
		id, items := waiting(t, 1)
		return c.do("POST", fmt.Sprintf("/api/v1/releases/%s/items/%d/rollout", id, items[0]), map[string]any{"action": "abort"})
	}
	all := func(t *testing.T) envelope {
		id, items := waiting(t, 3)
		return c.do("POST", "/api/v1/releases/"+id+"/rollout", map[string]any{"action": "abort", "items": items})
	}
	push := func(*testing.T) envelope {
		return c.do("POST", "/api/v1/kargo/push", map[string]any{"upstream": "acme"})
	}
	// nth stalls the nth request that has part in it.
	nth := func(n int, part string) func(string) time.Duration {
		return func(line string) time.Duration {
			if !strings.Contains(line, part) {
				return 0
			}
			if n--; n == 0 {
				return stalled
			}
			return 0
		}
	}
	const decide, readApp = "argocd POST", "argocd GET /api/v1/applications/cart-dev"

	for _, tc := range []struct {
		name   string
		do     func(*testing.T) envelope
		twin   bool
		stall  func(string) time.Duration
		writes int
		code   errcode.Code
		// says is in the message; results are the batch's, by item, "" for one
		// that went through.
		says    string
		results []string
		// audits are the details' done, unknown and incomplete.
		action string
		audits []string
	}{
		{name: "one, first of two changes stalls", do: one, twin: true, stall: nth(1, decide), writes: 1,
			code: errcode.UpstreamTimeout, says: "处理超时：cart 的结果未知", action: "release.rollout", audits: []string{"[] cart true"}},
		{name: "one, second of two changes stalls", do: one, twin: true, stall: nth(2, decide), writes: 2,
			code: errcode.UpstreamTimeout, says: "cart 已执行；cart-2 的结果未知", action: "release.rollout", audits: []string{"[cart] cart-2 true"}},
		{name: "one, reading stalls", do: one, stall: nth(1, readApp), writes: 0,
			code: errcode.UpstreamTimeout, says: "没有执行", action: "release.rollout"},
		{name: "batch, second item stalls", do: all, stall: nth(2, decide), writes: 2,
			code: errcode.OK, results: []string{"", "cart 的结果未知", "已到处理时限，没有执行"},
			action: "release.rollout", audits: []string{"<nil> <nil> <nil>", "[] cart true"}},
		{name: "batch, reading the second item stalls", do: all, stall: nth(2, readApp), writes: 1,
			code: errcode.OK, results: []string{"", "处理超时，没有执行", "已到处理时限，没有执行"},
			action: "release.rollout", audits: []string{"<nil> <nil> <nil>"}},
		{name: "batch, nothing sent", do: all, stall: nth(1, readApp), writes: 0,
			code: errcode.UpstreamTimeout, says: "没有执行", action: "release.rollout"},
		{name: "push, the commit stalls", do: push, stall: nth(1, "git POST"), writes: 1,
			code: errcode.UpstreamTimeout, says: "提交请求已发出，结果未知", action: "kargo.push", audits: []string{"<nil> commit true"}},
		{name: "push, reading the repository stalls", do: push, stall: nth(1, "/repository/tree"), writes: 0,
			code: errcode.UpstreamTimeout, says: "没有推送", action: "kargo.push"},
		{name: "push, rebuilding the catalog stalls", do: push, stall: nth(1, "argocd GET /api/v1/applications"), writes: 0,
			code: errcode.UpstreamTimeout, says: "没有推送", action: "kargo.push"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, before, err := s.Audit.List(ctx, audit.Filter{Action: tc.action}, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			f.Twin(tc.twin)
			f.Reset()
			f.Stall(tc.stall)
			defer f.Stall(nil)
			began := time.Now()
			env := tc.do(t)
			// What a request that went on regardless would have sent by now.
			time.Sleep(time.Until(began.Add(stalled + 500*time.Millisecond)))

			if writes, _ := f.Seen(); len(writes) != tc.writes {
				t.Errorf("sent %v, want %d", writes, tc.writes)
			}
			if env.Code != tc.code || !strings.Contains(env.Msg, tc.says) {
				t.Errorf("answered %d %q, want %d %q", env.Code, env.Msg, tc.code, tc.says)
			}
			if strings.Contains(env.Msg+string(env.Data), "127.0.0.1") {
				t.Errorf("the answer gives away an address: %s %s", env.Msg, env.Data)
			}
			var d struct {
				Results []struct {
					OK    bool   `json:"ok"`
					Error string `json:"error"`
				} `json:"results"`
			}
			if tc.results != nil {
				if err := json.Unmarshal(env.Data, &d); err != nil || len(d.Results) != len(tc.results) {
					t.Fatalf("results %s, %v", env.Data, err)
				}
			}
			for i, want := range tc.results {
				if r := d.Results[i]; r.OK != (want == "") || !strings.Contains(r.Error, want) {
					t.Errorf("item %d: %+v, want %q", i, r, want)
				}
			}
			list, total, err := s.Audit.List(ctx, audit.Filter{Action: tc.action}, 1, 10)
			if err != nil || int(total-before) != len(tc.audits) {
				t.Fatalf("%d audit records, %v; want %d", total-before, err, len(tc.audits))
			}
			var got []string
			for _, e := range list[:len(tc.audits)] {
				var d map[string]any
				if err := json.Unmarshal(e.Detail, &d); err != nil {
					t.Fatal(err)
				}
				got = append(got, fmt.Sprintf("%v %v %v", d["done"], d["unknown"], d["incomplete"]))
			}
			slices.Reverse(got)
			if !slices.Equal(got, tc.audits) {
				t.Errorf("audited %q, want %q", got, tc.audits)
			}
		})
	}
}
