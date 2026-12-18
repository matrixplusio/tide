package ci

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// The newest freight made after the mark, or in the mark's second and not
// seen then, is the one to report; stale freight and what runs are not.
func TestPickTakesTheNewestUnseenBuild(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	stale := cand(digestC, mark.Add(time.Hour))
	stale.Stale = "registry.example.com/acme/old"
	got, ok := pick([]plan.Candidate{cand(digestA, mark.Add(-time.Minute)), cand(digestB, mark), stale}, mark, nil, live{})
	if ok != pickNew || got.Digest != digestB {
		t.Errorf("got %+v %v, want the one made at the mark", got, ok)
	}
	if _, ok := pick([]plan.Candidate{cand(digestB, mark)}, mark, []string{digestB}, live{}); ok != pickNone {
		t.Error("freight seen at the mark came back as new")
	}
	running := cand(digestB, mark.Add(time.Minute))
	running.Current = true
	if _, ok := pick([]plan.Candidate{running}, mark, nil, live{cached: "running"}); ok != pickNone {
		t.Error("what runs was reported as a new build")
	}
}

// A warehouse recreated brings old images back with fresh creation times.
// The newest of them is what runs; the next one is older, and reporting it
// would roll the service back.
func TestPickDoesNotRollBack(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	old, now := mark.Add(-48*time.Hour), mark.Add(-time.Hour)
	running := cand(digestB, mark.Add(2*time.Second))
	running.Current, running.BuiltAt = true, &now
	older := cand(digestA, mark.Add(time.Second))
	older.BuiltAt = &old
	if got, ok := pick([]plan.Candidate{running, older}, mark, nil, live{cached: "running"}); ok != pickNone {
		t.Errorf("reported %s, which is what runs or older than it", got.Digest)
	}
	// The newest is not what runs, but was built before it.
	running.CreatedAt = &mark
	running.Current = true
	newer := mark.Add(time.Minute)
	older.CreatedAt = &newer
	if _, ok := pick([]plan.Candidate{running, older}, mark.Add(time.Second), nil, live{cached: "running"}); ok != pickNone {
		t.Error("an image built before the running one was reported")
	}
}

// Without both build times there is no telling an older image from a newer
// one — the registry was unreachable, say, while a recreated warehouse
// brought old images back. Wait rather than guess.
func TestPickWaitsWhenItCannotTellOlderFromNewer(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	built := mark.Add(-time.Hour)
	running := cand(digestA, mark)
	running.Current, running.BuiltAt = true, &built
	next := cand(digestB, mark.Add(time.Minute))
	if _, got := pick([]plan.Candidate{running, next}, mark, nil, live{cached: "running"}); got != pickUnsure {
		t.Errorf("new build of unknown age: got %v, want to wait", got)
	}
	next.BuiltAt, running.BuiltAt = &mark, nil
	if _, got := pick([]plan.Candidate{running, next}, mark, nil, live{cached: "running"}); got != pickUnsure {
		t.Errorf("running build of unknown age: got %v, want to wait", got)
	}
	// Something runs but its freight is gone: its age is unknown too.
	if _, got := pick([]plan.Candidate{next}, mark, nil, live{cached: "running"}); got != pickUnsure {
		t.Errorf("running freight not listed: got %v, want to wait", got)
	}
	// Nothing runs yet: there is nothing to roll back.
	next.BuiltAt = nil
	if _, got := pick([]plan.Candidate{next}, mark, nil, live{}); got != pickNew {
		t.Errorf("nothing runs: got %v, want it reported", got)
	}
}

// What Argo CD shows running stands in when Kargo's freight cannot say:
// the stage's freight is gone, or its image no longer inspects. And a stage
// Tide could not read is not taken for an empty one.
func TestPickFallsBackToWhatRuns(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	built, older, newer := mark.Add(-time.Hour), mark.Add(-48*time.Hour), mark
	next := cand(digestB, mark.Add(time.Minute))
	next.BuiltAt = &older
	if _, got := pick([]plan.Candidate{next}, mark, nil, live{image: argoImage, digest: digestA, builtAt: &built}); got != pickNone {
		t.Errorf("older than what Argo CD shows running: got %v", got)
	}
	next.BuiltAt = &newer
	if _, got := pick([]plan.Candidate{next}, mark, nil, live{image: argoImage, digest: digestA, builtAt: &built}); got != pickNew {
		t.Errorf("newer than what Argo CD shows running: got %v", got)
	}
	running := cand(digestA, mark)
	running.Current = true
	if _, got := pick([]plan.Candidate{running, next}, mark, nil, live{image: argoImage, digest: digestA, builtAt: &built}); got != pickNew {
		t.Errorf("running freight without a build time, Argo CD's used: got %v", got)
	}
	if _, got := pick([]plan.Candidate{next}, mark, nil, live{image: argoImage, digest: digestB}); got != pickNone {
		t.Errorf("what Argo CD shows running was reported: got %v", got)
	}
}

// A new service runs only its placeholder: an image Argo CD lists but the
// registry does not know, so no digest. That is not running anything, and
// its first build is reported. Same for an app whose only image is another
// repository's.
func TestPickTakesAPlaceholderForNothing(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	first := cand(digestB, mark.Add(time.Minute))
	placeholder := liveOf(&catalog.Deployment{Image: argoImage, Images: []string{argoImage + ":placeholder"}}, "")
	if _, got := pick([]plan.Candidate{first}, mark, nil, placeholder); got != pickNew {
		t.Errorf("first build behind a placeholder: got %v, want it reported", got)
	}
	other := liveOf(&catalog.Deployment{Image: "registry.example.com/acme/proxy", Digest: digestA}, "")
	if _, got := pick([]plan.Candidate{first}, mark, nil, other); got != pickNew {
		t.Errorf("first build beside another repository's image: got %v, want it reported", got)
	}
}

// The catalog's build time is for the freight it last saw in the stage. Once
// the stage holds another, that time says nothing about what runs: freshly
// promoted to Y, with the catalog still on the older X, a build between the
// two would pass as newer and replace Y.
func TestPickUsesTheCatalogOnlyForWhatItSaw(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	x, z := mark.Add(-48*time.Hour), mark.Add(-24*time.Hour)
	y := cand(digestB, mark.Add(time.Second))
	newer := cand(digestC, mark.Add(time.Minute))
	newer.BuiltAt = &z
	now := live{freight: y.Freight, cached: "x-freight", image: argoImage, digest: digestA, builtAt: &x}
	if _, got := pick([]plan.Candidate{y, newer}, mark, nil, now); got != pickUnsure {
		t.Errorf("judged by the freight the catalog saw before: got %v, want to wait", got)
	}
}

// Argo CD lists every image a service runs, and the first may be a sidecar's:
// its build time says nothing about the freight's, so it is not used.
func TestPickDoesNotJudgeByAnotherImage(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sidecar, older := mark.Add(-90*24*time.Hour), mark.Add(-48*time.Hour)
	next := cand(digestB, mark.Add(time.Minute))
	next.BuiltAt = &older
	if _, got := pick([]plan.Candidate{next}, mark, nil, live{cached: "running", image: "registry.example.com/acme/proxy", digest: digestA, builtAt: &sidecar}); got != pickUnsure {
		t.Errorf("judged by a sidecar's build time: got %v, want to wait", got)
	}
}

// What the stage holds now decides what runs, not the catalog's older view:
// the freight the catalog last saw running has since been replaced.
func TestPickGoesByTheStageAsReadNow(t *testing.T) {
	mark := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	before, now := mark.Add(-48*time.Hour), mark.Add(-time.Hour)
	was := cand(digestA, mark.Add(time.Second))
	was.Current, was.BuiltAt = true, &before
	is := cand(digestB, mark.Add(2*time.Second))
	is.BuiltAt = &now
	if _, got := pick([]plan.Candidate{was, is}, mark, nil, live{freight: is.Freight}); got != pickNone {
		t.Errorf("what the stage holds now was reported as new: %v", got)
	}
}

const argoImage = "registry.example.com/acme/cart"

// PostgreSQL keeps microseconds and Kargo stamps whole seconds; a time with
// more than either keeps must not make what was seen look new.
func TestPickComparesWholeSeconds(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 123456789, time.UTC)
	cands := []plan.Candidate{cand(digestA, at)}
	newest, seen := latest(cands)
	if _, got := pick(cands, newest.Truncate(time.Microsecond), seen, live{}); got != pickNone {
		t.Errorf("the freight seen at the mark came back as new: %v", got)
	}
}

// An upstream that runs out of time is left for the next pass; the others
// are still looked at, and a stopped pass stops.
func TestSweepSkipsASlowUpstreamOnly(t *testing.T) {
	job := func(upstream, svc string) discoverJob {
		return discoverJob{env: "dev", d: &catalog.Deployment{Upstream: upstream, Service: svc}}
	}
	jobs := []discoverJob{job("stuck", "a"), job("stuck", "b"), job("fine", "c"), job("stuck", "d"), job("fine", "e")}
	var ran []string
	next := sweep(context.Background(), jobs, 0, 20*time.Millisecond, time.Minute, func(ctx context.Context, j discoverJob) error {
		ran = append(ran, j.d.Service)
		if j.d.Upstream == "stuck" {
			<-ctx.Done()
			return slowReadError{ctx.Err()}
		}
		return nil
	})
	if strings.Join(ran, ",") != "a,c,e" {
		t.Errorf("ran %v, want the stuck upstream tried once and the rest done", ran)
	}
	// The next pass starts with the first one skipped, so b gets its turn
	// even if a hangs every time.
	if next != 1 {
		t.Errorf("next pass starts at %d, want 1", next)
	}
	// A write running out of time is not the upstream's doing.
	ran = nil
	sweep(context.Background(), jobs, 0, time.Second, time.Minute, func(_ context.Context, j discoverJob) error {
		ran = append(ran, j.d.Service)
		return fmt.Errorf("recording: %w", context.DeadlineExceeded)
	})
	if len(ran) != len(jobs) {
		t.Errorf("ran %v: a slow write was taken for a slow upstream", ran)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ran = nil
	sweep(ctx, jobs, 0, time.Second, time.Minute, func(context.Context, discoverJob) error {
		ran = append(ran, "x")
		cancel()
		return nil
	})
	if len(ran) != 1 {
		t.Errorf("went on %d times after the pass was stopped", len(ran)-1)
	}
}

// A pass stops starting services once its budget is spent, and the next
// begins where it stopped, wrapping round.
func TestSweepKeepsToItsBudgetAndTakesTurns(t *testing.T) {
	var jobs []discoverJob
	for _, svc := range []string{"a", "b", "c", "d"} {
		jobs = append(jobs, discoverJob{env: "dev", d: &catalog.Deployment{Upstream: "u", Service: svc}})
	}
	var ran []string
	run := func(_ context.Context, j discoverJob) error {
		ran = append(ran, j.d.Service)
		time.Sleep(30 * time.Millisecond)
		return nil
	}
	next := sweep(context.Background(), jobs, 2, time.Second, 50*time.Millisecond, run)
	if strings.Join(ran, ",") != "c,d" || next != 0 {
		t.Errorf("ran %v, next %d; want c,d then a", ran, next)
	}
	ran = nil
	if next := sweep(context.Background(), jobs, 1, time.Second, time.Minute, run); strings.Join(ran, ",") != "b,c,d,a" || next != 1 {
		t.Errorf("ran %v, next %d; want all from b, then b again", ran, next)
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
	labels := func(plan.Candidate) (map[string]string, error) { return map[string]string{LabelActor: "alice"}, nil }

	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{cand(digestA, t0)}, labels, live{}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestA)); err == nil {
		t.Fatal("an image that was already there became an intake")
	}
	// Nor on the next look, with nothing new beside it.
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{cand(digestA, t0)}, labels, live{}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestA)); err == nil {
		t.Fatal("the image that was there when discovery started became an intake on the next look")
	}

	later := []plan.Candidate{cand(digestA, t0), cand(digestB, t0.Add(time.Minute))}
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", later, labels, live{}); err != nil {
		t.Fatal(err)
	}
	in, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB))
	if err != nil {
		t.Fatalf("the new build is not an intake: %v", err)
	}
	// The image that was newest when discovery started is still not new.
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestA)); err == nil {
		t.Fatal("the image that was there when discovery started became an intake on the next look")
	}
	if in.Status != pg.IntakeWaiting || in.Actor != "alice" || in.TokenID != tok.ID || in.Image != "registry.example.com/acme/cart:v1" {
		t.Errorf("intake %+v", in)
	}
	if err := x.PG.CI.Resolve(ctx, in.ID, pg.IntakeFailed, "", "boom"); err != nil {
		t.Fatal(err)
	}
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", later, labels, live{}); err != nil {
		t.Fatal(err)
	}
	if again, _ := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); again.Status != pg.IntakeFailed {
		t.Errorf("seeing the image again reopened its intake: %s", again.Status)
	}

	// Turned off and on again, discovery starts from what is there then.
	if err := x.PG.CI.ForgetDiscovery(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, _ := x.PG.CI.DiscoveryMark(ctx, "dev", "cart"); ok {
		t.Error("the mark survived discovery being turned off")
	}
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", append(later, cand(digestC, t0.Add(2*time.Minute))), labels, live{}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestC)); err == nil {
		t.Error("an image built while discovery was off became an intake")
	}
}

// Waiting leaves the mark where it was, so the build is reported once its
// age can be told.
func TestIngestWaitsForTheBuildTimes(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour)
	built, rebuilt := t0.Add(-time.Hour), t0
	running := cand(digestA, t0)
	running.Current, running.BuiltAt = true, &built
	none := func(plan.Candidate) (map[string]string, error) { return nil, nil }
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{running}, none, live{cached: "running"}); err != nil {
		t.Fatal(err)
	}
	next := cand(digestB, t0.Add(time.Minute))
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{running, next}, none, live{cached: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err == nil {
		t.Fatal("a build of unknown age was reported")
	}
	next.BuiltAt = &rebuilt
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{running, next}, none, live{cached: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err != nil {
		t.Errorf("the build was not reported once its age was known: %v", err)
	}
}

// A build a pipeline already reported is handled, even when its age cannot
// be told: discovery moves past it rather than waiting on it for good.
func TestIngestMovesPastAReportedBuildOfUnknownAge(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	none := func(plan.Candidate) (map[string]string, error) { return nil, nil }
	running := cand(digestA, t0)
	running.Current = true
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{running}, none, live{cached: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.Accept(ctx, tok, Request{Service: "cart", Env: "dev", Digest: digestB}); err != nil {
		t.Fatal(err)
	}
	next := cand(digestB, t0.Add(time.Minute))
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{running, next}, none, live{cached: "running"}); err != nil {
		t.Fatal(err)
	}
	if mark, _, _, _ := x.PG.CI.DiscoveryMark(ctx, "dev", "cart"); !mark.Equal(t0.Add(time.Minute)) {
		t.Errorf("mark %v: stuck before a build the pipeline already reported", mark)
	}
}

// Labels that could not be read in time are not left off for good: no
// intake yet, and the mark stays so the next pass tries again.
func TestIngestRetriesWhenLabelsTimeOut(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour).Truncate(time.Second)
	slow := func(plan.Candidate) (map[string]string, error) { return nil, slowReadError{context.DeadlineExceeded} }
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", nil, slow, live{}); err != nil {
		t.Fatal(err)
	}
	err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{cand(digestB, t0)}, slow, live{})
	if !errors.As(err, new(slowReadError)) {
		t.Errorf("got %v, want the slow read passed on", err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err == nil {
		t.Error("an intake went in without the labels it timed out reading")
	}
	if mark, _, _, _ := x.PG.CI.DiscoveryMark(ctx, "dev", "cart"); !mark.IsZero() {
		t.Errorf("mark moved to %v past a build not yet reported", mark)
	}
}

// A pipeline that did reach Tide, under a key of its own and with the digest
// written its own way, has reported the image: discovery does not report it
// again.
func TestIngestDoesNotRepeatAPipelinesReport(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now().Add(-time.Hour)
	none := func(plan.Candidate) (map[string]string, error) { return nil, nil }
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", nil, none, live{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := x.Accept(ctx, tok, Request{Service: "cart", Env: "dev", Digest: digestB, Key: "pipeline-42"}); err != nil {
		t.Fatal(err)
	}
	if err := x.ingest(ctx, tok, SourceDiscovery, "dev", "cart", []plan.Candidate{cand(digestB, t0)}, none, live{}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.PG.CI.IntakeByKey(ctx, pg.ScopedKey("cart", "dev", digestB)); err == nil {
		t.Error("the image the pipeline reported was reported again")
	}
}

// Revoking the token stops discovery and forgets where it got to, so a new
// token starts from that moment instead of releasing what came in between.
func TestARevokedTokenStopsDiscoveryAndForgetsTheMark(t *testing.T) {
	x, tok := service(t)
	x.Hub = &catalog.Hub{Settings: x.Settings}
	ctx := context.Background()
	if err := x.Settings.Save(ctx, x.PG, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Discover: tok.ID},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := x.PG.CI.SetDiscoveryMark(ctx, "dev", "cart", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := x.PG.CI.RevokeToken(ctx, tok.ID); err != nil {
		t.Fatal(err)
	}
	x.discover(ctx)
	if _, _, ok, _ := x.PG.CI.DiscoveryMark(ctx, "dev", "cart"); ok {
		t.Error("the mark survived the token being revoked")
	}
}
