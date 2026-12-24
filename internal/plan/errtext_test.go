package plan

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tide/internal/audit"
	"tide/internal/catalog"
	"tide/internal/crypto"
	"tide/internal/settings"
	"tide/internal/testdb"
)

// A gate that cannot be read says so on the release page and in the refusal.
func TestAnUnreadableGateHidesTheSourcesAddress(t *testing.T) {
	kargo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "10.0.0.7 refused token: hunter2", http.StatusBadGateway)
	}))
	t.Cleanup(kargo.Close)
	s, _ := testdb.Setup(t)
	box, err := crypto.New("ZGV2LW9ubHktZW5jcnlwdGlvbi1rZXktMzItYnl0ZXM=")
	if err != nil {
		t.Fatal(err)
	}
	set := &settings.Store{PG: s, Box: box}
	ctx := context.Background()
	if err := set.Save(ctx, s, audit.System, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{
		{Name: "globex", ArgoCDURL: kargo.URL, ArgoCDToken: "t0ken", KargoURL: kargo.URL, KargoToken: "t0ken"}}}); err != nil {
		t.Fatal(err)
	}
	g := &Gate{Env: "qa", Label: "qa", Upstream: "globex", Project: "acme", Stage: "qa"}
	g.apply(ctx, &catalog.Hub{Settings: set, PG: s}, &Candidates{})
	if !strings.Contains(g.Problem, "HTTP 502") {
		t.Errorf("problem lost the status: %q", g.Problem)
	}
	for _, l := range []string{"http://", "127.0.0.1", "10.0.0.7", "hunter2"} {
		if strings.Contains(g.Problem, l) {
			t.Errorf("problem has %q: %s", l, g.Problem)
		}
	}
}
