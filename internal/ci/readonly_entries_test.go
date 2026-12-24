package ci

import (
	"context"
	"errors"
	"slices"
	"testing"

	"tide/internal/catalog"
	"tide/internal/store/pg"
	fake "tide/internal/testupstream"
	"tide/internal/upstream/kargo"
)

// What a build reported by a pipeline, a registry's event or discovery can
// set off, by its number in the list of write entries. The catalog is left
// as it was while acme was writable, which is what the nudge goes by.
func TestEveryCIEntryLeavesAnUpstreamItMayNotWrite(t *testing.T) {
	x, tok := service(t)
	ctx := context.Background()
	f := fake.New(t)
	in := pg.CIIntake{Service: "cart", Env: "dev", Digest: fake.DigestB, Reason: "fix checkout"}
	for _, st := range []fake.State{fake.Writable, fake.ReadOnly, fake.Removed} {
		t.Run("W14 nudge/"+string(st), func(t *testing.T) {
			x.Hub = &catalog.Hub{Settings: x.Settings, PG: x.PG}
			f.Use(ctx, t, x.Settings, x.PG, fake.Writable)
			if _, err := x.Hub.Snapshot(ctx, true); err != nil {
				t.Fatal(err)
			}
			f.Use(ctx, t, x.Settings, x.PG, st)
			f.Reset()
			x.Nudge(ctx, in)
			writes, refreshes := f.Seen()
			if st == fake.Writable {
				want := []string{
					"kargo GET /v1beta1/projects/acme/stages/dev",
					"kargo GET /v1beta1/projects/acme/warehouses/cart",
					"kargo POST /v1beta1/projects/acme/warehouses/cart/refresh",
				}
				if got := f.Requests(); !slices.Equal(got, want) {
					t.Fatalf("writable upstream was asked %v, want %v", got, want)
				}
				return
			}
			if len(writes) != 0 || refreshes != 0 {
				t.Errorf("sent %v and %d refreshes", writes, refreshes)
			}
			// Removed also moves the environment to another upstream, and
			// that one is not to be asked about acme's project either.
			if got := f.Requests(); st == fake.Removed && len(got) != 0 {
				t.Errorf("an upstream was still asked: %v", got)
			}
		})
		if st == fake.Writable {
			continue
		}
		t.Run("W15 release from CI/"+string(st), func(t *testing.T) {
			x.Hub = &catalog.Hub{Settings: x.Settings, PG: x.PG}
			f.Use(ctx, t, x.Settings, x.PG, st)
			f.Reset()
			want := map[fake.State]error{fake.ReadOnly: kargo.ErrNotConfigured, fake.Removed: ErrNotDeployed}[st]
			if _, err := x.release(ctx, in); !errors.Is(err, want) {
				t.Errorf("release: %v, want %v", err, want)
			}
			snap, err := x.Hub.Snapshot(ctx, true)
			if err != nil {
				t.Fatal(err)
			}
			if jobs := discoverJobs(snap, "dev", tok); len(jobs) != 0 {
				t.Errorf("discovery looks at %+v", jobs)
			}
			if jobs := pushJobs(snap, tok, []string{"dev"}, []Push{{Image: fake.Image, Tag: "v2"}}); len(jobs) != 0 {
				t.Errorf("a push looks at %+v", jobs)
			}
			if writes, refreshes := f.Seen(); len(writes) != 0 || refreshes != 0 {
				t.Errorf("sent %v and %d refreshes", writes, refreshes)
			}
		})
	}
}
