package executor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"tide/internal/audit"
	"tide/internal/notify"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/upstream"
)

// refusal is an upstream that names itself, its neighbours and the request's
// own credential in what it answers.
const refusal = status + `, sent t0ken`

// status is what it says about itself when it is not answering a refusal: no
// request of Tide's is at hand there, so it has none of Tide's to quote.
const status = `no route from argocd-server.argocd.svc.cluster.local to 10.0.0.7:8080, token: hunter2hunter2`

// leaks are the parts of it that belong in no record and no message.
var leaks = []string{"http://", "https://", "127.0.0.1", "10.0.0.7", "example.com", "svc.cluster", "hunter2", "t0ken"}

// channel is a chat group that keeps what it was sent.
type channel struct {
	mu   sync.Mutex
	sent []string
}

func (c *channel) ServeHTTP(_ http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, string(b))
}

func (u *lostUpstream) announceTo(c *channel) {
	u.t.Helper()
	// Both layouts: a card lists every kind of item, plain text only some.
	srv := httptest.NewServer(c)
	u.t.Cleanup(srv.Close)
	if err := u.set.Save(context.Background(), u.s, audit.System, settings.SectionNotify, &settings.Notify{
		Channels: []settings.Channel{{Name: "ops", Kind: "webhook", URL: srv.URL, Enabled: true},
			{Name: "cards", Kind: "lark", URL: srv.URL, Enabled: true}},
		Rules: []settings.NotifyRule{{Name: "all", Enabled: true, Envs: []string{"*"}, Events: []string{notify.EventFailed},
			Channels: []string{"ops", "cards"}}},
	}); err != nil {
		u.t.Fatal(err)
	}
	u.e.Notifier = &notify.Notifier{Settings: u.set}
}

// scripted answers each step the way the test says.
type scripted struct {
	ItemExecutor
	validate, execute, poll error
	status                  ItemStatus
}

func (s scripted) Validate(context.Context, *release.Item) error { return s.validate }
func (s scripted) Execute(context.Context, *release.Item) (string, error) {
	return "ref", s.execute
}
func (s scripted) Poll(context.Context, *release.Item) (ItemStatus, error) { return s.status, s.poll }

// Every way an item can fail with an upstream's words in it, followed to the
// record, the audit log, the notification and the server log.
func TestFailuresLeaveTheUpstreamsAddressInTheLog(t *testing.T) {
	refused := func() error {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://argocd.example.com/api/v1/applications/cart-dev", nil)
		req.Header.Set("Authorization", "Bearer t0ken")
		return fmt.Errorf("Deployment/cart: %w", upstream.NewHTTPError(req, req.URL.String(), http.StatusBadGateway, refusal))
	}
	const public = "GET [address]: HTTP 502: no route from [address] to [address], token: [redacted], sent [redacted]"
	image := input(t, release.KindImage, release.ImagePayload{Upstream: "acme", Service: "cart", Env: "dev", Freight: "f1",
		To: release.Artifact{Digest: "sha256:" + strings.Repeat("b", 64), Tag: "v2"}})
	for name, tt := range map[string]struct {
		item    release.ItemInput
		ex      ItemExecutor // nil: the real one, asking an Argo CD that refuses
		pending bool
		timeout time.Duration
		want    string
	}{
		"validate":       {item: image, ex: scripted{validate: refused()}, pending: true, want: "validate: Deployment/cart: " + public},
		"execute":        {item: image, ex: scripted{execute: refused()}, pending: true, want: "Deployment/cart: " + public},
		"poll timed out": {item: image, ex: scripted{poll: refused()}, want: "last poll error: Deployment/cart: " + public},
		"upstream says failed": {item: image, ex: scripted{status: ItemStatus{Done: true, Error: "Errored: step push: " + status}}, timeout: time.Hour,
			want: "Errored: step push: no route from [address] to [address], token: [redacted]"},
		"still waiting": {item: image, ex: scripted{status: ItemStatus{Waiting: "Argo CD sync Running: " + status}},
			want: "still waiting: Argo CD sync Running: no route from [address] to [address], token: [redacted]"},
		"scale": {item: scaleTo3(t), want: "last poll error: GET [address]: HTTP 502: no route from [address]"},
		"sync":  {item: syncCart(t, false), want: "last poll error: GET [address]: HTTP 502: no route from [address]"},
	} {
		t.Run(name, func(t *testing.T) {
			argo := newArgoState(t, 2)
			down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, refusal, http.StatusBadGateway)
			}))
			t.Cleanup(down.Close)
			argo.url = down.URL
			u := inFlight(t, argo, tt.item)
			if tt.ex != nil {
				u.e.Executors = map[string]ItemExecutor{release.KindImage: tt.ex}
			}
			switch {
			case tt.pending:
				u.restart()
			case tt.ex != nil:
				// inFlight knows no reference for a promotion.
				r, err := u.s.Releases.Get(context.Background(), u.id)
				if err == nil {
					err = u.s.Releases.MarkExecuted(context.Background(), r.Items[0], "dev.1")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			ops := &channel{}
			u.announceTo(ops)
			core, logs := observer.New(zapcore.WarnLevel)
			t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

			it := u.poll(tt.timeout)
			if it.Status != release.ItemFailed || !strings.Contains(it.Error, tt.want) {
				t.Fatalf("item is %s: %q\nwant %q", it.Status, it.Error, tt.want)
			}
			entries, _, err := u.s.Audit.List(context.Background(), audit.Filter{Target: u.id, Action: "item.failed"}, 1, 10)
			if err != nil || len(entries) != 1 {
				t.Fatalf("%d audit records of the failure, %v", len(entries), err)
			}
			sent := strings.Join(ops.sent, "\n")
			want := 2
			if tt.ex == nil {
				want = 1 // plain text has no line for this kind
			}
			if len(ops.sent) != 2 || strings.Count(sent, "[address]") < want {
				t.Fatalf("notifications %q, want two, the reason in %d", ops.sent, want)
			}
			for where, text := range map[string]string{"record": it.Error, "audit": string(entries[0].Detail), "notification": sent} {
				for _, l := range leaks {
					if strings.Contains(text, l) {
						t.Errorf("%s has %q: %s", where, l, text)
					}
				}
			}

			full := logs.FilterMessage("full error text").All()
			if len(full) != 1 {
				t.Fatalf("%d lines with the full text, want 1", len(full))
			}
			f := full[0].ContextMap()
			if f["release"] != u.id || f["item"] != it.ID || !strings.Contains(f["error"].(string), "10.0.0.7:8080") {
				t.Errorf("log line %v does not lead from the record to the address", f)
			}
			for _, line := range logs.All() {
				if s := fmt.Sprint(line.ContextMap()); strings.Contains(s, "hunter2") || strings.Contains(s, "t0ken") {
					t.Errorf("credential in the log: %s", s)
				}
			}
		})
	}
}

// restart replaces the release with one whose item has not been sent yet.
func (u *lostUpstream) restart() {
	u.t.Helper()
	ctx := context.Background()
	old, err := u.s.Releases.Get(ctx, u.id)
	if err != nil {
		u.t.Fatal(err)
	}
	if err := u.s.Releases.FinishItem(ctx, old.Items[0], release.ItemFailed, "replaced"); err != nil {
		u.t.Fatal(err)
	}
	r, err := u.s.Releases.Create(ctx, tester, release.CreateInput{Env: "dev", Reason: "again", Items: []release.ItemInput{
		{Kind: old.Items[0].Kind, Sequence: 1, Payload: old.Items[0].Payload}}})
	if err != nil {
		u.t.Fatal(err)
	}
	if _, err := u.s.Releases.Submit(ctx, tester, r.ID); err != nil {
		u.t.Fatal(err)
	}
	if _, err := u.s.Releases.Confirm(ctx, tester, r.ID, 0, time.Hour, nil); err != nil {
		u.t.Fatal(err)
	}
	u.id = r.ID
}

// The one failure written while a decision is awaited names the refusal too.
func TestAnUnsentAbortIsRecordedAsBefore(t *testing.T) {
	argo := newArgoState(t, 2)
	argo.pausedAt = time.Now().Add(-3 * time.Hour)
	u := inFlight(t, argo, syncOf(t, false, cartRollout))
	u.withoutKargo()
	u.e.switchTimeout = time.Hour
	const want = "等待决定超过 1h0m0s；上游只读，未发中止，部署端的发布仍停在半路，需要在部署端人工处理：upstream acme: kargo: not configured for this upstream"
	if it := u.poll(24 * time.Hour); it.Error != want {
		t.Errorf("recorded %q\nwant %q", it.Error, want)
	}
}
