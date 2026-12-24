package ci

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/notify"
	"tide/internal/settings"
	"tide/internal/store/pg"
	fake "tide/internal/testupstream"
)

const refusal = "GET https://kargo.example.com/v1beta1/projects: HTTP 403: 10.0.0.7 refused password=hunter2"

func clean(t *testing.T, where, text string) {
	t.Helper()
	if !strings.Contains(text, "HTTP 403") {
		t.Errorf("%s lost the status: %s", where, text)
	}
	for _, l := range []string{"kargo.example.com", "10.0.0.7", "hunter2"} {
		if strings.Contains(text, l) {
			t.Errorf("%s has %q: %s", where, l, text)
		}
	}
}

// ops subscribes a webhook to events and returns what it was sent.
func ops(t *testing.T, x *Service, events ...string) *[]string {
	t.Helper()
	sent := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(b, &m)
		*sent = append(*sent, m.Text)
	}))
	t.Cleanup(srv.Close)
	if err := x.Settings.Save(context.Background(), x.PG, audit.System, settings.SectionNotify, &settings.Notify{
		Channels: []settings.Channel{{Name: "ops", Kind: "webhook", URL: srv.URL, Enabled: true}},
		Rules:    []settings.NotifyRule{{Name: "all", Enabled: true, Envs: []string{"*"}, Events: events, Channels: []string{"ops"}}},
	}); err != nil {
		t.Fatal(err)
	}
	x.Notifier = &notify.Notifier{Settings: x.Settings}
	return sent
}

// A refusal nothing has better words for falls back to the error itself.
func TestARefusedReportHidesTheUpstreamsAddress(t *testing.T) {
	x, tok := service(t)
	x.Hub = nil
	ctx := context.Background()
	sent := ops(t, x, notify.EventBuildStranded)
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	in, _, err := x.reject(ctx, tok, Request{Service: "cart", Env: "dev"}, errors.New(refusal))
	if err == nil || in == nil {
		t.Fatalf("intake %v, %v", in, err)
	}
	clean(t, "intake", in.Error)
	list, _, err := x.PG.Audit.List(ctx, audit.Filter{Action: "ci.rejected"}, 1, 1)
	if err != nil || len(list) != 1 {
		t.Fatalf("%d audit records, %v", len(list), err)
	}
	clean(t, "audit", string(list[0].Detail))
	if len(*sent) != 1 {
		t.Fatalf("notifications %q", *sent)
	}
	clean(t, "notification", (*sent)[0])
	full := logs.FilterMessage("full error text").All()
	if len(full) != 1 || full[0].ContextMap()["intake_key"] != in.Key ||
		!strings.Contains(full[0].ContextMap()["error"].(string), "https://kargo.example.com") {
		t.Errorf("log lines %v do not lead from the intake to the address", full)
	}
}

// Kargo's own account of why no freight came, on the expired intake and in
// the message about it.
func TestAnExpiredIntakeHidesTheRegistrysAddress(t *testing.T) {
	x, tok := service(t)
	ctx := context.Background()
	f := fake.New(t)
	x.Hub = &catalog.Hub{Settings: x.Settings, PG: x.PG}
	f.Use(ctx, t, x.Settings, x.PG, fake.Writable)
	sent := ops(t, x, notify.EventBuildStranded)
	in, _, err := x.PG.CI.Accept(ctx, pg.CIIntake{Key: "k", Service: "cart", Env: "dev", Digest: "sha256:" + strings.Repeat("c", 64), TokenID: tok.ID})
	if err != nil {
		t.Fatal(err)
	}
	msg := "no freight arrived: " + refusal
	if err := x.PG.CI.Resolve(ctx, in.ID, pg.IntakeExpired, "", msg); err != nil {
		t.Fatal(err)
	}
	x.stranded(ctx, *in, msg)
	got, err := x.PG.CI.IntakeByKey(ctx, in.Key)
	if err != nil {
		t.Fatal(err)
	}
	clean(t, "intake", got.Error)
	if len(*sent) != 1 {
		t.Fatalf("notifications %q", *sent)
	}
	clean(t, "notification", (*sent)[0])
}

// What a pipeline says about its own build is its message, not an upstream's
// error, and is passed on as it was sent.
func TestAPipelinesOwnWordsAreKept(t *testing.T) {
	x, tok := service(t)
	sent := ops(t, x, notify.EventBuildFailed)
	const detail = "npm ERR! 404 https://npm.example.com/left-pad"
	in, _, err := x.acceptFailure(context.Background(), tok, Request{Service: "cart", Env: "dev", Detail: detail})
	if err != nil {
		t.Fatal(err)
	}
	if in.Error != detail || len(*sent) != 1 || !strings.Contains((*sent)[0], detail) {
		t.Errorf("intake %q, notifications %q", in.Error, *sent)
	}
}
