package kargo

import (
	"cmp"
	"context"
	"os"
	"slices"
	"testing"
	"time"
)

// TestCompatibility runs every call Tide makes against a real Kargo, and
// checks the fields Tide reads off each answer — the part a version change
// breaks silently, since a renamed field decodes as empty rather than failing.
//
// Skipped unless TIDE_TEST_KARGO_URL and TIDE_TEST_KARGO_TOKEN are set. The
// Kargo needs the pipeline internal/kargogen's TestWriteCompatPipeline writes
// (project kargo-trade, warehouse order-api, stages order-api-dev and
// order-api-qa), applied, with git credentials for the repository it names.
// It promotes, so point it at a Kargo kept for testing.
func TestCompatibility(t *testing.T) {
	url, token := os.Getenv("TIDE_TEST_KARGO_URL"), os.Getenv("TIDE_TEST_KARGO_TOKEN")
	if url == "" || token == "" {
		t.Skip("set TIDE_TEST_KARGO_URL and TIDE_TEST_KARGO_TOKEN to run against a real Kargo")
	}
	project := cmp.Or(os.Getenv("TIDE_TEST_KARGO_PROJECT"), "kargo-trade")
	const warehouse, dev, qa = "order-api", "order-api-dev", "order-api-qa"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	c := New(url, token, false)

	// Only shown, never relied on: Kargo v1.12 answers this RPC with 405.
	if v, err := c.GetVersionInfo(ctx); err != nil {
		t.Logf("GetVersionInfo: %v (Tide falls back to Reachable)", err)
	} else {
		t.Logf("Kargo version %s", v)
	}
	if err := c.Reachable(ctx, project); err != nil {
		t.Fatalf("Reachable: %v", err)
	}

	projects, err := c.ListProjects(ctx)
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	if !slices.Contains(projects, project) {
		t.Fatalf("ListProjects %v lacks %s", projects, project)
	}

	stages, err := c.ListStages(ctx, project)
	if err != nil {
		t.Fatalf("ListStages: %v", err)
	}
	names := []string{}
	for _, s := range stages {
		names = append(names, s.Metadata.Name)
	}
	if !slices.Contains(names, dev) || !slices.Contains(names, qa) {
		t.Fatalf("ListStages %v lacks %s or %s", names, dev, qa)
	}

	// What the catalog and the CI intake read off a stage's spec.
	st, err := c.GetStage(ctx, project, qa)
	if err != nil {
		t.Fatalf("GetStage: %v", err)
	}
	if ws, direct := st.Warehouses(); !slices.Equal(ws, []string{warehouse}) || direct {
		t.Errorf("%s: warehouses %v direct %v, want [%s] fed by a stage", qa, ws, direct, warehouse)
	}
	if up := st.UpstreamStages(); !slices.Equal(up, []string{dev}) {
		t.Errorf("%s: upstream stages %v, want [%s]", qa, up, dev)
	}
	if st.Var("imageRepo") == "" || st.Var("appPath") == "" {
		t.Errorf("%s: step vars not read (imageRepo %q, appPath %q)", qa, st.Var("imageRepo"), st.Var("appPath"))
	}
	if st.Metadata.Labels["tide.io/service"] != "order-api" {
		t.Errorf("%s: labels %v", qa, st.Metadata.Labels)
	}

	// A new build: refresh the warehouse, then wait for freight the first
	// stage can take.
	if err := (&Writer{c}).RefreshWarehouse(ctx, project, warehouse); err != nil {
		t.Errorf("RefreshWarehouse: %v", err)
	}
	if wh, err := c.GetWarehouse(ctx, project, warehouse); err != nil {
		t.Errorf("GetWarehouse: %v", err)
	} else if len(wh.Status.Conditions) == 0 {
		t.Errorf("GetWarehouse: no conditions read")
	}
	var freight Freight
	waitFor(ctx, t, "freight available to "+dev, func() bool {
		avail, err := c.QueryFreight(ctx, project, dev)
		if err != nil {
			t.Fatalf("QueryFreight %s: %v", dev, err)
		}
		if len(avail) == 0 {
			return false
		}
		freight = avail[0]
		return true
	})
	if freight.Metadata.Name == "" || len(freight.Images) == 0 || freight.Images[0].Tag == "" || freight.Images[0].Digest == "" {
		t.Fatalf("freight fields not read: %+v", freight)
	}
	if freight.Origin.Kind != "Warehouse" || freight.Origin.Name != warehouse {
		t.Errorf("freight origin %+v", freight.Origin)
	}
	t.Logf("freight %s: %s:%s", freight.Metadata.Name, freight.Images[0].RepoURL, freight.Images[0].Tag)

	promoted := promote(ctx, t, c, project, dev, freight.Metadata.Name)

	// The next environment takes what the one before verified.
	waitFor(ctx, t, "freight verified in "+dev, func() bool {
		avail, err := c.QueryFreight(ctx, project, qa)
		if err != nil {
			t.Fatalf("QueryFreight %s: %v", qa, err)
		}
		return slices.ContainsFunc(avail, func(f Freight) bool {
			_, ok := f.Status.VerifiedIn[dev]
			return f.Metadata.Name == promoted && ok
		})
	})
	promote(ctx, t, c, project, qa, promoted)

	list, err := c.ListPromotions(ctx, project, qa)
	if err != nil {
		t.Fatalf("ListPromotions: %v", err)
	}
	if len(list) == 0 || list[0].Spec.Stage != qa {
		t.Errorf("ListPromotions %s: %d promotions, first for %q", qa, len(list), firstStage(list))
	}
}

// promote does what a release does: starts the promotion, follows it to the
// end, and reads the stage it landed in. It returns the freight promoted.
func promote(ctx context.Context, t *testing.T, c *Client, project, stage, freight string) string {
	t.Helper()
	p, err := (&Writer{c}).PromoteToStage(ctx, project, stage, freight)
	if err != nil {
		t.Fatalf("PromoteToStage %s: %v", stage, err)
	}
	if p == nil || p.Metadata.Name == "" {
		t.Fatalf("PromoteToStage %s: no promotion name", stage)
	}
	var got *Promotion
	waitFor(ctx, t, "promotion "+p.Metadata.Name, func() bool {
		got, err = c.GetPromotion(ctx, project, p.Metadata.Name)
		if err != nil {
			t.Fatalf("GetPromotion: %v", err)
		}
		return got.Terminal()
	})
	if got.Status.Phase != "Succeeded" {
		t.Fatalf("promotion to %s ended %s: %s %+v", stage, got.Status.Phase, got.Status.Message, got.Status.StepExecutionMetadata)
	}
	if got.Status.FinishedAt == nil || len(got.Status.StepExecutionMetadata) == 0 || got.Spec.Freight != freight {
		t.Errorf("promotion fields not read: finishedAt %v, %d steps, freight %q", got.Status.FinishedAt, len(got.Status.StepExecutionMetadata), got.Spec.Freight)
	}

	var st *Stage
	waitFor(ctx, t, stage+" holding "+freight, func() bool {
		st, err = c.GetStage(ctx, project, stage)
		if err != nil {
			t.Fatalf("GetStage: %v", err)
		}
		cur := st.Current()
		return cur != nil && cur.Name == freight
	})
	if cur := st.Current(); len(cur.Images) == 0 || cur.Images[0].Digest == "" {
		t.Errorf("%s: current freight images not read: %+v", stage, cur)
	}
	if st.Status.LastPromotion == nil || st.Status.LastPromotion.Name != p.Metadata.Name {
		t.Errorf("%s: last promotion not read: %+v", stage, st.Status.LastPromotion)
	}
	if st.Status.CurrentPromotion != nil {
		t.Errorf("%s: still promoting %s after it finished", stage, st.Status.CurrentPromotion.Name)
	}
	t.Logf("%s: promoted %s by %s", stage, freight, p.Metadata.Name)
	return freight
}

func waitFor(ctx context.Context, t *testing.T, what string, done func() bool) {
	t.Helper()
	for !done() {
		select {
		case <-ctx.Done():
			t.Fatalf("gave up waiting for %s", what)
		case <-time.After(3 * time.Second):
		}
	}
}

func firstStage(list []Promotion) string {
	if len(list) == 0 {
		return ""
	}
	return list[0].Spec.Stage
}
