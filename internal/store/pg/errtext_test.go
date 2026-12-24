package pg_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"tide/internal/audit"
	"tide/internal/release"
	"tide/internal/store/pg"
	"tide/internal/testdb"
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

func observe(t *testing.T) *observer.ObservedLogs {
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	return logs
}

// logged checks that the one full line names the record and has the address.
func logged(t *testing.T, logs *observer.ObservedLogs, key string, id any) {
	t.Helper()
	all := logs.FilterMessage("full error text").All()
	if len(all) != 1 {
		t.Fatalf("%d lines with the full text, want 1", len(all))
	}
	f := all[0].ContextMap()
	text := f["error"].(string)
	if f[key] != id || !strings.Contains(text, "https://kargo.example.com/v1beta1/projects") || strings.Contains(text, "hunter2") {
		t.Errorf("log line %v", f)
	}
}

func TestResolvedIntakeHidesTheUpstreamsAddress(t *testing.T) {
	s, _ := testdb.Setup(t)
	ctx := context.Background()
	tok, _ := token(t, s, "e")
	in, _, err := s.CI.Accept(ctx, pg.CIIntake{Key: "k", Service: "cart", Env: "dev", TokenID: tok.ID})
	if err != nil {
		t.Fatal(err)
	}
	logs := observe(t)
	if err := s.CI.Resolve(ctx, in.ID, pg.IntakeFailed, "", refusal); err != nil {
		t.Fatal(err)
	}
	got, err := s.CI.IntakeByKey(ctx, in.Key)
	if err != nil {
		t.Fatal(err)
	}
	clean(t, "intake", got.Error)
	logged(t, logs, "intake_id", in.ID)
}

func TestCancelHidesAnErrorsAddressButNotAPersonsWords(t *testing.T) {
	s, _ := testdb.Setup(t)
	ctx := context.Background()
	logs := observe(t)
	why := func(cancel func(id string) error) string {
		t.Helper()
		r, err := s.Releases.Create(ctx, alice, release.CreateInput{Env: "dev", Reason: "ship", Items: []release.ItemInput{
			{Kind: release.KindRestart, Sequence: 1, Payload: json.RawMessage(`{"service":"cart","env":"dev","app":"cart-dev","workloads":[{"kind":"Deployment","name":"cart"}]}`)}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := cancel(r.ID); err != nil {
			t.Fatal(err)
		}
		list, _, err := s.Audit.List(ctx, audit.Filter{Target: r.ID, Action: "release.cancel"}, 1, 1)
		if err != nil || len(list) != 1 {
			t.Fatalf("%d audit records, %v", len(list), err)
		}
		var d struct {
			Why string `json:"why"`
		}
		if err := json.Unmarshal(list[0].Detail, &d); err != nil {
			t.Fatal(err)
		}
		return d.Why
	}
	var id string
	got := why(func(r string) error {
		id = r
		return s.Releases.CancelFailed(ctx, alice, r, "submit", errors.New(refusal))
	})
	clean(t, "audit", got)
	if !strings.HasPrefix(got, "submit failed: GET [address]: HTTP 403") {
		t.Errorf("why = %q", got)
	}
	logged(t, logs, "release", id)

	const typed = "see https://wiki.example.com/why"
	if got := why(func(r string) error { _, err := s.Releases.Cancel(ctx, alice, r, typed); return err }); got != typed {
		t.Errorf("a person's reason became %q", got)
	}
}
