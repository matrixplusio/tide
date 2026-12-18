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
	"tide/internal/ci"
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

// The registry endpoint end to end: the token, the environments it counts
// for, and what is answered for each kind of event.
func TestRegistryEndpoint(t *testing.T) {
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
	// Until setup is done nothing but setup answers.
	if _, _, err := su.CreateAdmin(ctx, setup.AdminInput{Username: "admin", Name: "Admin", Password: pw, ConfirmPassword: pw}); err != nil {
		t.Fatal(err)
	}
	hub := &catalog.Hub{Settings: set}
	cis := &ci.Service{PG: s, Settings: set, Hub: hub}
	cfg, _ := config.Load("")
	eng, err := server.Engine(cfg, v1.Deps{PG: s, Settings: set, Auth: a, Access: acc, Setup: su, Hub: hub,
		Notifier: &notify.Notifier{Settings: set}, CI: cis}, http.NotFoundHandler())
	if err != nil {
		t.Fatal(err)
	}
	mint := func(id string) string {
		t.Helper()
		plain, hash, prefix, err := ci.NewToken()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CI.CreateToken(ctx, pg.CIToken{ID: id, Name: id[:4], Prefix: prefix, CreatedBy: "local:alice", CreatedByName: "Alice"}, hash); err != nil {
			t.Fatal(err)
		}
		return plain
	}
	harbor := mint("11111111-1111-1111-1111-111111111111")
	pipeline := mint("22222222-2222-2222-2222-222222222222")
	if err := set.Save(ctx, s, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: "11111111-1111-1111-1111-111111111111"},
		{Name: "qa", Tier: "testing", CI: settings.CIApprove},
	}}); err != nil {
		t.Fatal(err)
	}
	post := func(token, body string) (int, errcode.Code, string) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/v1/ci/registry", strings.NewReader(body))
		r.Host = "tide.test"
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		eng.ServeHTTP(w, r)
		var env struct {
			Code errcode.Code    `json:"code"`
			Data json.RawMessage `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &env)
		return w.Code, env.Code, string(env.Data)
	}
	digest := "sha256:" + strings.Repeat("ab", 32)
	push := `{"type":"PUSH_ARTIFACT","event_data":{"resources":[{"digest":"` + digest +
		`","tag":"v2","resource_url":"registry.example.com/acme/cart:v2"}],"repository":{"name":"cart"}}}`
	other := `{"type":"DELETE_ARTIFACT","event_data":{"resources":[]}}`

	if st, _, _ := post("", push); st != http.StatusUnauthorized {
		t.Errorf("no token: %d", st)
	}
	if _, code, _ := post("not-a-token", push); code != errcode.CITokenInvalid {
		t.Errorf("unknown token: %d", code)
	}
	// A pipeline's token is valid, but no environment discovers with it —
	// for any event, so a misconfigured webhook shows up at once.
	for _, body := range []string{push, other} {
		if st, code, _ := post(pipeline, body); st != http.StatusForbidden || code != errcode.Forbidden {
			t.Errorf("pipeline token: %d %d", st, code)
		}
	}
	if st, _, data := post(harbor, other); st != http.StatusOK || data != `{"queued":0}` {
		t.Errorf("another event: %d %s", st, data)
	}
	if st, _, data := post(harbor, push); st != http.StatusOK || data != `{"queued":1}` {
		t.Errorf("push: %d %s", st, data)
	}
	if st, code, _ := post(harbor, strings.Replace(push, digest, "sha256:short", 1)); st != http.StatusBadRequest || code != errcode.ValidationFailed {
		t.Errorf("bad digest: %d %d", st, code)
	}
}
