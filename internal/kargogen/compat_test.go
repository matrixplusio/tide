package kargogen

import (
	"cmp"
	"os"
	"path/filepath"
	"testing"

	"tide/internal/catalog"
	"tide/internal/settings"
)

// TestWriteCompatPipeline writes the pipeline a Kargo compatibility run
// applies: what this generator produces, for one service in two
// environments, so that a new Kargo version is checked against the YAML
// Tide actually pushes rather than against a hand-written copy of it.
//
// Skipped unless TIDE_KARGO_COMPAT_DIR names where to write. The repository
// is the one the promotions commit to; the image is a public one with
// semantic version tags, so a run needs no registry of its own. See
// internal/upstream/kargo/compat_test.go for the run itself.
func TestWriteCompatPipeline(t *testing.T) {
	dir := os.Getenv("TIDE_KARGO_COMPAT_DIR")
	if dir == "" {
		t.Skip("set TIDE_KARGO_COMPAT_DIR to write the compatibility pipeline")
	}
	repo := cmp.Or(os.Getenv("TIDE_KARGO_COMPAT_REPO"), "http://git.example.com/acme/k8s-apps.git")
	image := cmp.Or(os.Getenv("TIDE_KARGO_COMPAT_IMAGE"), "ghcr.io/stefanprodan/podinfo")
	at := func(env string) *catalog.Deployment {
		return &catalog.Deployment{
			Env: env, App: "order-api-" + env, Workload: true,
			Image: image, Repo: repo, RepoPath: "acme/trade/order-api/" + env, Revision: "main",
		}
	}
	snap := &catalog.Snapshot{Services: []catalog.Service{svc("order-api", "trade", at("dev"), at("qa"))}}
	r := Generate(snap, envs("dev", "qa"), Options{
		NamePrefix:    "kargo-",
		ImageStrategy: settings.StrategySemVer,
		TagPattern:    cmp.Or(os.Getenv("TIDE_KARGO_COMPAT_TAGS"), `^6\.[0-9]+\.[0-9]+$`),
	})
	if len(r.Skipped) > 0 || r.FileCount == 0 {
		t.Fatalf("nothing to apply: %d files, skipped %v", r.FileCount, r.Skipped)
	}
	for _, f := range r.Files() {
		path := filepath.Join(dir, f.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(f.YAML), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", path)
	}
}
