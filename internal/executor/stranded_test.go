package executor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tide/internal/catalog"
	"tide/internal/crypto"
	"tide/internal/release"
	"tide/internal/settings"
	"tide/internal/testdb"
	outside "tide/internal/testupstream"
)

// A rollout stopped for a person whose upstream is then lost, by a change made
// straight in the settings, past the check that refuses it. Tide cannot finish
// it; what is left is to end the item, let go of the service, and say plainly
// what somebody has to do where the rollout lives.
func TestAWaitWhoseUpstreamIsLostSaysWhatIsLeftToDo(t *testing.T) {
	for _, c := range []struct {
		name, kind string
		lost       outside.State
		why        string
	}{
		{"sync, read-only", release.KindSync, outside.ReadOnly, "上游只读"},
		{"image, read-only", release.KindImage, outside.ReadOnly, "上游只读"},
		{"sync, removed", release.KindSync, outside.Removed, "上游已不存在"},
		{"image, removed", release.KindImage, outside.Removed, "上游已不存在"},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, owner := testdb.Setup(t)
			ctx := context.Background()
			box, err := crypto.New("ZGV2LW9ubHktZW5jcnlwdGlvbi1rZXktMzItYnl0ZXM=")
			if err != nil {
				t.Fatal(err)
			}
			set := &settings.Store{PG: s, Box: box}
			f := outside.New(t)
			f.Use(ctx, t, set, s, outside.Writable)
			hub := &catalog.Hub{Settings: set, PG: s}
			e := &Engine{PG: s, switchTimeout: 2 * time.Hour, Executors: map[string]ItemExecutor{
				release.KindSync: Sync{Hub: hub}, release.KindImage: Image{Hub: hub}}}

			w := release.Workload{Group: rolloutGroup, Version: rolloutVersion, Kind: rolloutKind, Namespace: "acme-dev", Name: "cart"}
			var payload any = release.SyncPayload{Upstream: "acme", Service: "cart", Env: "dev", App: "cart-dev", Revision: "abc1234",
				Workloads: []release.Workload{w},
				Changes:   []release.ResourceChange{{Kind: "ConfigMap", Namespace: "acme-dev", Name: "cart", Action: release.ChangeUpdate, Diff: "x"}}}
			ref := "sync@" + time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339) + "@abc1234"
			if c.kind == release.KindImage {
				payload = release.ImagePayload{Upstream: "acme", Project: "acme", Stage: "dev", Service: "cart", Env: "dev", App: "cart-dev",
					Freight: outside.FreightB, Image: outside.Image, To: release.Artifact{Tag: "v2", Digest: outside.DigestB}}
				ref = "dev.promo"
			}
			b, _ := json.Marshal(payload)
			in := release.CreateInput{Env: "dev", Reason: "stranded", Items: []release.ItemInput{{Kind: c.kind, Sequence: 1, Payload: b}}}
			r, err := s.Releases.Create(ctx, tester, in)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Releases.Submit(ctx, tester, r.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Releases.Confirm(ctx, tester, r.ID, 0, time.Hour, nil); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.Releases.StartItem(ctx, r.Items[0].ID); err != nil || !ok {
				t.Fatalf("start item: %v %v", ok, err)
			}
			if err := s.Releases.MarkExecuted(ctx, r.Items[0], ref); err != nil {
				t.Fatal(err)
			}
			get := func() *release.Release {
				t.Helper()
				got, err := s.Releases.Get(ctx, r.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			poll := func(timeout time.Duration) {
				t.Helper()
				if err := e.advance(ctx, get(), timeout); err != nil {
					t.Fatal(err)
				}
			}

			if c.kind == release.KindImage {
				// The stand-in never gets an image as far as its rollout.
				if ok, err := s.Releases.MarkPaused(ctx, r.Items[0].ID, time.Now().Add(-time.Hour)); err != nil || !ok {
					t.Fatalf("mark paused: %v %v", ok, err)
				}
			} else {
				poll(time.Hour)
			}
			if it := get().Items[0]; it.Status != release.ItemExecuting || it.PausedSince == nil {
				t.Fatalf("item is %s (%s), paused since %v; it should start out waiting for a decision", it.Status, it.Error, it.PausedSince)
			}

			f.Use(ctx, t, set, s, c.lost)
			f.Reset()
			poll(time.Hour)
			if it := get().Items[0]; it.Status != release.ItemExecuting {
				t.Fatalf("item is %s (%s) before its time is up, want executing", it.Status, it.Error)
			}
			// Both clocks run out, each by this process's own time: which one
			// ends the item depends on whether the rollout can still be read.
			if res := owner.Exec(`UPDATE release_items SET started_at = $2 WHERE release_id = $1 AND started_at IS NOT NULL`,
				r.ID, time.Now().Add(-time.Minute)); res.Error != nil || res.RowsAffected != 1 {
				t.Fatalf("move the start: %d rows, %v", res.RowsAffected, res.Error)
			}
			e.switchTimeout = 30 * time.Minute
			poll(30 * time.Second)

			got := get()
			it := got.Items[0]
			if it.Status != release.ItemFailed || got.Status != release.Failed {
				t.Fatalf("item is %s (%s), release %s, want both failed", it.Status, it.Error, got.Status)
			}
			for _, want := range []string{c.why, "未发中止", "部署端的发布仍停在半路", "需要在部署端人工处理"} {
				if !strings.Contains(it.Error, want) {
					t.Errorf("reason %q does not say %q", it.Error, want)
				}
			}
			if it.PausedSince != nil {
				t.Error("a finished item still counts as waiting for a decision")
			}
			if writes, _ := f.Seen(); len(writes) != 0 {
				t.Errorf("wrote upstream: %v", writes)
			}
			next, err := s.Releases.Create(ctx, tester, in)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Releases.Submit(ctx, tester, next.ID); err != nil {
				t.Errorf("the service is still held: %v", err)
			}
		})
	}
}

// The upstream is there and merely not answering: nobody has lost the way to
// decide, so the reason stays what it was.
func TestStrandedNoteIsOnlyForALostUpstream(t *testing.T) {
	if got := strandedNote(context.DeadlineExceeded); got != "" {
		t.Errorf("note %q for an upstream that is still configured", got)
	}
}
