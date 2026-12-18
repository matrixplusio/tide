package ci

import (
	"context"
	"testing"
	"time"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/plan"
	"tide/internal/settings"
	"tide/internal/store/pg"
)

const (
	digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	digestC = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

func cand(digest string, at time.Time) plan.Candidate {
	return plan.Candidate{Freight: digest[7:15], Image: "registry.example.com/acme/cart", Tag: "v1", Digest: digest, CreatedAt: &at}
}

// What was there before the mark is not a new build; what came at or after
// it is, unless it cannot be released at all.
func TestFreshTakesWhatCameAfterTheMark(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stale := cand(digestC, mark.Add(time.Hour))
	stale.Stale = "registry.example.com/acme/old"
	news, newest := fresh([]plan.Candidate{cand(digestA, mark.Add(-time.Minute)), cand(digestB, mark), stale}, mark)
	if len(news) != 1 || news[0].Digest != digestB {
		t.Errorf("news %+v, want only the one made at the mark", news)
	}
	if !newest.Equal(mark.Add(time.Hour)) {
		t.Errorf("newest %v", newest)
	}
}

// Labels are what the image says about itself: each value is held to the
// rules a pipeline's report is, and one that fails them is dropped.
func TestFromLabelsKeepsOnlyWellFormedValues(t *testing.T) {
	r := fromLabels(map[string]string{
		LabelRevision: "0123456789abcdef0123456789abcdef01234567",
		LabelSource:   "https://git.example.com/acme/cart",
		LabelPipeline: "https://git.example.com/acme/cart/-/pipelines/42",
		LabelActor:    "alice",
		LabelReason:   "fix totals\x1b[31m\nsecond line",
		LabelJira:     "OPS-1",
	})
	if r.Commit == "" || r.Repo == "" || r.Pipeline == "" || r.Actor != "alice" || r.JiraTicket != "OPS-1" || r.Reason != "fix totals[31m\nsecond line" {
		t.Errorf("good labels: %+v", r)
	}
	r = fromLabels(map[string]string{
		LabelRevision: "not-a-sha",
		LabelSource:   "javascript:alert(1)",
		LabelPipeline: "ftp://git.example.com/x",
		LabelActor:    "bob\x00",
		LabelJira:     "nope",
	})
	if r.Commit != "" || r.Repo != "" || r.Pipeline != "" || r.Actor != "" || r.JiraTicket != "" {
		t.Errorf("bad labels went through: %+v", r)
	}
	if r := fromLabels(nil); r.Commit != "" || r.Repo != "" || r.Pipeline != "" || r.Actor != "" || r.Reason != "" || r.JiraTicket != "" {
		t.Errorf("no labels: %+v", r)
	}
}

// The first look only sets the mark; an image made after it becomes one
// intake, carrying what its labels said, and no more than one however
// often it is seen — not even once its intake has failed.
func TestIngestReportsEachNewBuildOnce(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour)
	labels := func(plan.Candidate) map[string]string { return map[string]string{LabelActor: "alice"} }

	if err := x.ingest(ctx, tok, "dev", "cart", []plan.Candidate{cand(digestA, t0)}, labels); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestA)); err == nil {
		t.Fatal("an image that was already there became an intake")
	}

	later := []plan.Candidate{cand(digestA, t0), cand(digestB, t0.Add(time.Minute))}
	if err := x.ingest(ctx, tok, "dev", "cart", later, labels); err != nil {
		t.Fatal(err)
	}
	in, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB))
	if err != nil {
		t.Fatalf("the new build is not an intake: %v", err)
	}
	if in.Status != pg.IntakeWaiting || in.Actor != "alice" || in.TokenID != tok.ID || in.Image != "registry.example.com/acme/cart:v1" {
		t.Errorf("intake %+v", in)
	}
	if err := x.PG.CI.Resolve(ctx, in.ID, pg.IntakeFailed, "", "boom"); err != nil {
		t.Fatal(err)
	}
	if err := x.ingest(ctx, tok, "dev", "cart", later, labels); err != nil {
		t.Fatal(err)
	}
	if again, _ := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); again.Status != pg.IntakeFailed {
		t.Errorf("seeing the image again reopened its intake: %s", again.Status)
	}

	// Turned off and on again, discovery starts from what is there then.
	if err := x.PG.CI.ForgetDiscovery(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := x.PG.CI.DiscoveryMark(ctx, "dev", "cart"); ok {
		t.Error("the mark survived discovery being turned off")
	}
	if err := x.ingest(ctx, tok, "dev", "cart", append(later, cand(digestC, t0.Add(2*time.Minute))), labels); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestC)); err == nil {
		t.Error("an image built while discovery was off became an intake")
	}
}
