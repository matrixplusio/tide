package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tide/internal/settings"
	"tide/internal/upstream/kargo"
	"tide/internal/upstream/repo"
)

// An upstream without a Kargo gets no writer at all, and a client whose
// transport refuses what the types let through.
func TestBuildMakesNoWriterForAReadOnlyUpstream(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, kargoURL string
		writable       bool
	}{
		{"no Kargo", "", false},
		{"a Kargo address of only a slash", "/", false},
		{"with Kargo", "https://kargo.example.com", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				got++
				_, _ = w.Write([]byte(`{}`))
			}))
			defer srv.Close()
			c := Build(settings.Upstream{Name: "acme", ArgoCDURL: srv.URL, ArgoCDToken: "t0ken", KargoURL: tc.kargoURL}, nil)
			if (c.writer != nil) != tc.writable {
				t.Errorf("writer made: %v, want %v", c.writer != nil, tc.writable)
			}
			err := c.ArgoCD.Refresh(ctx, "cart-dev")
			if tc.writable {
				if err != nil || got != 1 {
					t.Errorf("refresh: %d sent, err %v", got, err)
				}
				return
			}
			if !errors.Is(err, kargo.ErrNotConfigured) || !strings.Contains(err.Error(), "acme") || strings.Contains(err.Error(), "127.0.0.1") {
				t.Errorf("refresh: %v, want ErrNotConfigured naming acme and no address", err)
			}
			if got != 0 {
				t.Errorf("%d requests sent, want none", got)
			}
			if err := c.ArgoCD.RefreshPushed(ctx, "cart-dev"); err != nil || got != 1 {
				t.Errorf("the refresh a pushed scale waits on: %d sent, err %v", got, err)
			}
		})
	}
}

// Committing reads nothing of the Writer, so one that nobody was given has to
// be told apart.
func TestAWriterNobodyWasGivenCommitsNothing(t *testing.T) {
	sent := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent++
		_, _ = w.Write([]byte(`{"default_branch":"main"}`))
	}))
	defer srv.Close()
	files := []repo.File{{Path: "a.yaml", Content: "a: 1"}}
	given := Build(settings.Upstream{Name: "acme", KargoURL: "https://kargo.example.com"}, nil).writer
	for name, w := range map[string]*Writer{
		"nil": nil, "zero": {}, "around a read-only upstream": {Clients: Build(settings.Upstream{Name: "acme"}, nil)},
		"around a writable one": {Clients: given.Clients},
	} {
		for what, p := range map[string]repo.Pusher{
			"manifests": w.Manifests(settings.AppsRepo{BaseURL: srv.URL, Project: "acme/apps", Token: "t"}),
			"pipelines": w.Pipelines(settings.PipelineRepo{BaseURL: srv.URL, Project: "acme/apps", Token: "t"}),
		} {
			if _, err := p.Push(context.Background(), "main", "m", files, nil); !errors.Is(err, kargo.ErrNotConfigured) {
				t.Errorf("%s, %s: %v, want ErrNotConfigured", name, what, err)
			}
		}
	}
	if sent != 0 {
		t.Errorf("%d requests sent", sent)
	}
	if _, err := given.Manifests(settings.AppsRepo{BaseURL: srv.URL, Project: "acme/apps", Token: "t"}).Push(context.Background(), "main", "m", files, nil); errors.Is(err, kargo.ErrNotConfigured) || sent == 0 {
		t.Errorf("a real one: %d sent, err %v; the cases prove nothing", sent, err)
	}
}
