package executor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/crypto"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/store/pg"
	"tide/internal/testdb"
	"tide/internal/upstream/kargo"
)

// argoState is an Argo CD with one Application, already synced, holding one
// workload: a settled Deployment, or a Rollout that stopped for a person at
// pausedAt. It keeps every request, so a test can tell reads from writes.
type argoState struct {
	url string

	mu          sync.Mutex
	replicas    int
	restartedAt string
	pausedAt    time.Time
	aborted     bool
	reads       int
	refreshes   int
	writes      []string
}

func newArgoState(t *testing.T, replicas int) *argoState {
	t.Helper()
	a := &argoState{replicas: replicas}
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	a.url = srv.URL
	return a
}

func (a *argoState) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method != http.MethodGet {
		var body struct {
			Action       string `json:"action"`
			Kind         string `json:"kind"`
			ResourceName string `json:"resourceName"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.writes = append(a.writes, strings.TrimSpace(body.Action+" "+body.Kind+"/"+body.ResourceName))
		switch body.Action {
		case "restart":
			a.restartedAt = time.Now().UTC().Format(time.RFC3339)
		case "abort":
			a.aborted = true
		}
		_, _ = w.Write([]byte("{}"))
		return
	}
	a.reads++
	if r.URL.Query().Get("refresh") != "" {
		a.refreshes++
	}
	if !strings.HasSuffix(r.URL.Path, "/resource") {
		resources := []map[string]any{}
		if !a.pausedAt.IsZero() {
			resources = append(resources, map[string]any{"group": cartRollout.Group, "version": cartRollout.Version,
				"kind": cartRollout.Kind, "namespace": cartRollout.Namespace, "name": cartRollout.Name})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{
			"resources":      resources,
			"operationState": map[string]any{"phase": "Succeeded", "startedAt": time.Now().UTC()},
		}})
		return
	}
	annotations := map[string]any{}
	if a.restartedAt != "" {
		annotations[restartedAtAnnotation] = a.restartedAt
	}
	n := a.replicas
	obj := map[string]any{
		"metadata": map[string]any{"generation": 1},
		"spec": map[string]any{"replicas": n,
			"template": map[string]any{"metadata": map[string]any{"annotations": annotations}}},
		"status": map[string]any{"observedGeneration": 1, "replicas": n, "updatedReplicas": n, "readyReplicas": n, "availableReplicas": n},
	}
	if r.URL.Query().Get("kind") == rolloutKind {
		obj["spec"].(map[string]any)["strategy"] = map[string]any{"canary": map[string]any{
			"steps": []any{map[string]any{"setWeight": 20}, map[string]any{"pause": map[string]any{}}}}}
		status := map[string]any{"observedGeneration": "1", "phase": "Paused", "currentPodHash": "new", "stableRS": "old", "currentStepIndex": 1,
			"pauseConditions": []any{map[string]any{"reason": "CanaryPauseStep", "startTime": a.pausedAt.UTC().Format(time.RFC3339)}}}
		if a.aborted {
			status = map[string]any{"observedGeneration": "1", "phase": "Degraded", "currentPodHash": "new", "stableRS": "old", "abort": true}
		}
		obj["status"] = status
	}
	manifest, _ := json.Marshal(obj)
	_ = json.NewEncoder(w).Encode(map[string]string{"manifest": string(manifest)})
}

func (a *argoState) seen() (reads, refreshes int, writes []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reads, a.refreshes, append([]string(nil), a.writes...)
}

// lostUpstream is a release in flight on upstream acme, whose settings the
// test then changes underneath it.
type lostUpstream struct {
	t     *testing.T
	s     *pg.Store
	owner *gorm.DB
	set   *settings.Store
	hub   *catalog.Hub
	argo  *argoState
	e     *Engine
	id    string
}

func inFlight(t *testing.T, argo *argoState, item release.ItemInput) *lostUpstream {
	t.Helper()
	s, owner := testdb.Setup(t)
	box, err := crypto.New("ZGV2LW9ubHktZW5jcnlwdGlvbi1rZXktMzItYnl0ZXM=")
	if err != nil {
		t.Fatal(err)
	}
	set := &settings.Store{PG: s, Box: box}
	hub := &catalog.Hub{Settings: set, PG: s}
	u := &lostUpstream{t: t, s: s, owner: owner, set: set, hub: hub, argo: argo, e: &Engine{PG: s, Executors: map[string]ItemExecutor{
		release.KindScale: Scale{Hub: hub, Settings: set},
		release.KindSync:  Sync{Hub: hub},
	}}}
	u.withKargo()
	if _, err := hub.Writable(context.Background(), "acme"); err != nil {
		t.Fatalf("upstream should start out writable: %v", err)
	}

	ctx := context.Background()
	r, err := s.Releases.Create(ctx, tester, release.CreateInput{Env: "dev", Reason: "poll", Items: []release.ItemInput{item}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Releases.Submit(ctx, tester, r.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Releases.Confirm(ctx, tester, r.ID, 0, time.Hour, nil); err != nil {
		t.Fatal(err)
	}
	u.id = r.ID
	// Recorded as sent, without sending it: these tests are about what
	// happens afterwards. The executors stay the real ones, because the
	// engine asks them what else they can do.
	ref := map[string]string{release.KindScale: "abc1234",
		release.KindSync: "sync@" + time.Now().UTC().Format(time.RFC3339) + "@abc1234"}[item.Kind]
	if ok, err := s.Releases.StartItem(ctx, r.Items[0].ID); err != nil || !ok {
		t.Fatalf("start item: %v %v", ok, err)
	}
	if err := s.Releases.MarkExecuted(ctx, r.Items[0], ref); err != nil {
		t.Fatal(err)
	}
	return u
}

// save stores the upstreams the way the settings API does: the catalog
// generation moves with them, or the hub would keep its old clients.
func (u *lostUpstream) save(items ...settings.Upstream) {
	u.t.Helper()
	ctx := context.Background()
	if err := u.set.Save(ctx, u.s, audit.System, settings.SectionUpstreams, &settings.Upstreams{Items: items}); err != nil {
		u.t.Fatal(err)
	}
	if err := u.s.Cache.Bump(ctx, pg.ScopeCatalog); err != nil {
		u.t.Fatal(err)
	}
}

func (u *lostUpstream) withKargo() {
	u.t.Helper()
	u.save(settings.Upstream{Name: "acme", ArgoCDURL: u.argo.url, ArgoCDToken: "t0ken", KargoURL: "http://kargo.example.com", KargoToken: "t0ken"})
}

func (u *lostUpstream) withoutKargo() {
	u.t.Helper()
	u.save(settings.Upstream{Name: "acme", ArgoCDURL: u.argo.url, ArgoCDToken: "t0ken"})
	if _, err := u.hub.Writable(context.Background(), "acme"); !errors.Is(err, kargo.ErrNotConfigured) {
		u.t.Fatalf("upstream should be read-only now: %v", err)
	}
}

func (u *lostUpstream) removed() {
	u.t.Helper()
	u.save(settings.Upstream{Name: "globex", ArgoCDURL: u.argo.url, ArgoCDToken: "t0ken", KargoURL: "http://kargo.example.com", KargoToken: "t0ken"})
}

// poll runs the engine once and returns the release's one item as recorded.
func (u *lostUpstream) poll(timeout time.Duration) release.Item {
	u.t.Helper()
	ctx := context.Background()
	r, err := u.s.Releases.Get(ctx, u.id)
	if err != nil {
		u.t.Fatal(err)
	}
	if err := u.e.advance(ctx, r, timeout); err != nil {
		u.t.Fatal(err)
	}
	if r, err = u.s.Releases.Get(ctx, u.id); err != nil {
		u.t.Fatal(err)
	}
	return r.Items[0]
}

// startedAMinuteAgo moves the item's start by this process's clock, the one the
// engine measures with: the database stamped it with its own, and when that one
// runs ahead by more than the test has taken so far, even a zero timeout has not
// passed yet. Only a start the claim wrote is moved: filling in a missing one
// would hide that the item could never time out.
func (u *lostUpstream) startedAMinuteAgo() {
	u.t.Helper()
	res := u.owner.Exec(`UPDATE release_items SET started_at = $2 WHERE release_id = $1 AND started_at IS NOT NULL`,
		u.id, time.Now().Add(-time.Minute))
	if res.Error != nil || res.RowsAffected != 1 {
		u.t.Fatalf("move the start of the claimed item: %d rows, %v, want the one it was claimed with", res.RowsAffected, res.Error)
	}
}

// pollOverdue polls an item that is past its execution timeout. The same start
// is first held against a longer one: the timeout passed in has to decide, not
// a fixed limit.
func (u *lostUpstream) pollOverdue() release.Item {
	u.t.Helper()
	u.startedAMinuteAgo()
	if it := u.poll(2 * time.Minute); it.Status != release.ItemExecuting {
		u.t.Fatalf("a minute into a timeout of two the item is %s (%s), want executing", it.Status, it.Error)
	}
	return u.poll(30 * time.Second)
}

func input(t *testing.T, kind string, payload any) release.ItemInput {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return release.ItemInput{Kind: kind, Sequence: 1, Payload: b}
}

var cartRollout = release.Workload{Group: rolloutGroup, Version: rolloutVersion, Kind: rolloutKind, Namespace: "acme-dev", Name: "cart"}

var cart = release.Workload{Group: "apps", Version: "v1", Kind: "Deployment", Namespace: "acme-dev", Name: "cart"}

func scaleTo3(t *testing.T) release.ItemInput {
	return input(t, release.KindScale, release.ScalePayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev",
		Path: "cart/dev.yaml", From: 2, To: 3, Workload: cart})
}

func syncCart(t *testing.T, restart bool) release.ItemInput {
	return syncOf(t, restart, cart)
}

func syncOf(t *testing.T, restart bool, w release.Workload) release.ItemInput {
	return input(t, release.KindSync, release.SyncPayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev",
		Revision: "abc1234", Restart: restart, Workloads: []release.Workload{w},
		Changes: []release.ResourceChange{{Kind: "ConfigMap", Namespace: "acme-dev", Name: "cart", Action: release.ChangeUpdate, Diff: "x"}}})
}

func TestLandedChangeSucceedsAfterKargoIsRemoved(t *testing.T) {
	for name, item := range map[string]release.ItemInput{"scale": scaleTo3(t), "sync": syncCart(t, false)} {
		t.Run(name, func(t *testing.T) {
			argo := newArgoState(t, 3)
			u := inFlight(t, argo, item)
			u.withoutKargo()

			if it := u.poll(time.Hour); it.Status != release.ItemSucceeded {
				t.Fatalf("item is %s (%s), want succeeded", it.Status, it.Error)
			}
			reads, refreshes, writes := argo.seen()
			if reads == 0 {
				t.Error("reported success without reading Argo CD")
			}
			if len(writes) != 0 {
				t.Errorf("watching a read-only upstream wrote to it: %v", writes)
			}
			if name == "scale" && refreshes != 1 {
				t.Errorf("scale poll asked for %d refreshes, want 1", refreshes)
			}
		})
	}
}

// Reading the result must not turn into assuming it: a change that has not
// landed still waits, and still fails when its time is up.
func TestChangeThatNeverLandsStillTimesOutAfterKargoIsRemoved(t *testing.T) {
	argo := newArgoState(t, 2)
	u := inFlight(t, argo, scaleTo3(t))
	u.withoutKargo()

	if it := u.poll(time.Hour); it.Status != release.ItemExecuting {
		t.Fatalf("item is %s (%s), want executing", it.Status, it.Error)
	}
	it := u.pollOverdue()
	if it.Status != release.ItemFailed || !strings.Contains(it.Error, "timed out") || !strings.Contains(it.Error, "现在是 2，要 3") {
		t.Fatalf("item is %s (%s), want a timeout naming the count it waits for", it.Status, it.Error)
	}
}

func TestChangeFailsNamingARemovedUpstream(t *testing.T) {
	for name, item := range map[string]release.ItemInput{"scale": scaleTo3(t), "sync": syncCart(t, false)} {
		t.Run(name, func(t *testing.T) {
			argo := newArgoState(t, 3)
			u := inFlight(t, argo, item)
			u.removed()

			if it := u.poll(time.Hour); it.Status != release.ItemExecuting {
				t.Fatalf("item is %s (%s) before its timeout, want executing", it.Status, it.Error)
			}
			it := u.pollOverdue()
			if it.Status != release.ItemFailed || !strings.Contains(it.Error, `unknown upstream "acme"`) {
				t.Fatalf("item is %s (%s), want failed naming the upstream", it.Status, it.Error)
			}
			if reads, _, writes := argo.seen(); reads != 0 || len(writes) != 0 {
				t.Errorf("a removed upstream was still called: %d reads, writes %v", reads, writes)
			}
		})
	}
}

// The restart a sync still owes is a change of its own, sent from Poll. It is
// the one thing here a read-only upstream must refuse.
func TestOwedRestartIsNotSentAfterKargoIsRemoved(t *testing.T) {
	argo := newArgoState(t, 3)
	u := inFlight(t, argo, syncCart(t, true))
	u.withoutKargo()

	r, err := u.s.Releases.Get(context.Background(), u.id)
	if err != nil {
		t.Fatal(err)
	}
	st, err := Sync{Hub: u.hub}.Poll(context.Background(), &r.Items[0])
	if st.Done || !errors.Is(err, kargo.ErrNotConfigured) {
		t.Fatalf("poll = %+v, %v, want an unfinished item and ErrNotConfigured", st, err)
	}
	if it := u.poll(time.Hour); it.Status != release.ItemExecuting {
		t.Fatalf("item is %s (%s) before its timeout, want executing", it.Status, it.Error)
	}
	it := u.pollOverdue()
	if it.Status != release.ItemFailed || !strings.Contains(it.Error, "配置已同步，重启未发出") {
		t.Fatalf("item is %s (%s), want failed saying what was and was not done", it.Status, it.Error)
	}
	if _, _, writes := argo.seen(); len(writes) != 0 {
		t.Errorf("a read-only upstream was written to: %v", writes)
	}
}

func TestOwedRestartIsSentOnceKargoIsBack(t *testing.T) {
	argo := newArgoState(t, 3)
	u := inFlight(t, argo, syncCart(t, true))
	u.withoutKargo()
	u.poll(time.Hour)
	u.withKargo()

	if it := u.poll(time.Hour); it.Status != release.ItemExecuting {
		t.Fatalf("item is %s (%s), want executing while it restarts", it.Status, it.Error)
	}
	if it := u.poll(time.Hour); it.Status != release.ItemSucceeded {
		t.Fatalf("item is %s (%s), want succeeded", it.Status, it.Error)
	}
	if _, _, writes := argo.seen(); len(writes) != 1 || writes[0] != "restart Deployment/cart" {
		t.Errorf("writes = %v, want exactly one restart", writes)
	}
}

// Nobody can let the rollout go on or abort it from Tide any more, so the wait
// has to end by itself; an item left executing would hold the service forever.
func TestUndecidedRolloutFailsAtItsTimeoutAfterKargoIsRemoved(t *testing.T) {
	argo := newArgoState(t, 3)
	argo.pausedAt = time.Now().Add(-time.Hour)
	item := syncOf(t, false, cartRollout)
	u := inFlight(t, argo, item)
	u.withoutKargo()

	// The time to decide is the one that counts, not the execution timeout,
	// already passed when the wait is first seen.
	u.e.switchTimeout = 2 * time.Hour
	u.startedAMinuteAgo()
	if it := u.poll(30 * time.Second); it.Status != release.ItemExecuting || it.PausedSince == nil {
		t.Fatalf("item is %s (%s), paused since %v, want still waiting", it.Status, it.Error, it.PausedSince)
	}

	u.e.switchTimeout = 30 * time.Minute
	it := u.poll(time.Hour)
	if it.Status != release.ItemFailed || !strings.Contains(it.Error, "上游只读，未发中止") || !strings.Contains(it.Error, "仍停在半路") {
		t.Fatalf("item is %s (%s), want failed saying the rollout was not aborted", it.Status, it.Error)
	}
	if it.PausedSince != nil {
		t.Error("a finished item still counts as waiting for a decision")
	}
	if _, _, writes := argo.seen(); len(writes) != 0 {
		t.Errorf("a read-only upstream was written to: %v", writes)
	}

	ctx := context.Background()
	r, err := u.s.Releases.Get(ctx, u.id)
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != release.Failed {
		t.Errorf("release is %s, want failed", r.Status)
	}
	next, err := u.s.Releases.Create(ctx, tester, release.CreateInput{Env: "dev", Reason: "next", Items: []release.ItemInput{item}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := u.s.Releases.Submit(ctx, tester, next.ID); err != nil {
		t.Errorf("the service is still held: %v", err)
	}
}

func TestUndecidedRolloutIsAbortedWhileKargoIsThere(t *testing.T) {
	argo := newArgoState(t, 3)
	argo.pausedAt = time.Now().Add(-time.Hour)
	u := inFlight(t, argo, syncOf(t, false, cartRollout))
	u.e.switchTimeout = 30 * time.Minute

	if it := u.poll(time.Hour); it.Status != release.ItemExecuting {
		t.Fatalf("item is %s (%s), want executing until the abort is seen", it.Status, it.Error)
	}
	if it := u.poll(time.Hour); it.Status != release.ItemFailed || !strings.Contains(it.Error, "rollout aborted") {
		t.Fatalf("item is %s (%s), want failed as aborted", it.Status, it.Error)
	}
	if _, _, writes := argo.seen(); len(writes) != 1 || writes[0] != "abort Rollout/cart" {
		t.Errorf("writes = %v, want exactly one abort", writes)
	}
}
