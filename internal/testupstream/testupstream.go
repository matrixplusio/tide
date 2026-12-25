// Package testupstream is a stand-in for everything outside Tide that a
// release can change — Argo CD, Kargo and the git host — recording what
// reached it, so a test can count changes instead of trusting an error.
package testupstream

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"tide/internal/audit"
	"tide/internal/settings"
	"tide/internal/store/pg"
)

// State is what the settings say about upstream acme.
type State string

const (
	Writable State = "writable"
	ReadOnly State = "read-only" // still there, its Kargo address gone
	Removed  State = "removed"   // no upstream of that name; globex serves dev
)

// What the fakes hold: service cart in environment dev, as Application
// cart-dev, with a Deployment running v1, a blue-green Rollout stopped for a
// person that still keeps its previous ReplicaSet, and git naming v2.
const (
	Image   = "registry.example.com/acme/cart"
	DigestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	DigestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// FreightA carries v1, FreightB v2; the stage holds FreightB.
	FreightA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	FreightB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type Fake struct {
	ArgoURL, KargoURL, GitURL string
	// globex is another site altogether, holding nothing of acme's.
	globexArgoURL, globexKargoURL string

	mu        sync.Mutex
	requests  []string
	writes    []string
	refreshes int
	stall     func(line string) time.Duration
	twin      bool
}

func New(t *testing.T) *Fake {
	t.Helper()
	f := &Fake{}
	serve := func(name string, h http.HandlerFunc) string {
		srv := httptest.NewServer(f.record(name, h))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	f.ArgoURL = serve("argocd", f.argo)
	f.KargoURL = serve("kargo", kargo)
	f.GitURL = serve("git", git)
	empty := func(w http.ResponseWriter, _ *http.Request) { reply(w, obj{"items": []any{}}) }
	f.globexArgoURL = serve("globex-argocd", empty)
	f.globexKargoURL = serve("globex-kargo", kargo)
	return f
}

// Seen returns the requests that change something, and how many asked Argo
// CD to re-read git, since the last Reset.
func (f *Fake) Seen() (writes []string, refreshes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.writes...), f.refreshes
}

// Requests is everything received since the last Reset, reads included.
func (f *Fake) Requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requests...)
}

// Stall makes every request wait before it is answered for as long as by
// says, given it the way Seen and Requests list it; it counts as received all
// the same. Nil answers at once again.
func (f *Fake) Stall(by func(line string) time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stall = by
}

// Twin gives cart-dev a second Rollout, cart-2, stopped like the first.
func (f *Fake) Twin(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.twin = on
}

func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests, f.writes, f.refreshes = nil, nil, 0
}

// Use saves the settings that put acme in this state, the way the settings
// API does: the catalog generation moves with them.
func (f *Fake) Use(ctx context.Context, t *testing.T, set *settings.Store, s *pg.Store, st State) {
	t.Helper()
	up := settings.Upstream{Name: "acme", ArgoCDURL: f.ArgoURL, ArgoCDToken: "t0ken", KargoURL: f.KargoURL, KargoToken: "t0ken"}
	switch st {
	case ReadOnly:
		up.KargoURL, up.KargoToken = "", ""
	case Removed:
		up.Name, up.ArgoCDURL, up.KargoURL = "globex", f.globexArgoURL, f.globexKargoURL
	}
	if err := set.Save(ctx, s, audit.System, settings.SectionUpstreams, &settings.Upstreams{Items: []settings.Upstream{up}}); err != nil {
		t.Fatal(err)
	}
	if err := set.Save(ctx, s, audit.System, "environments", &settings.Environments{Items: []settings.Environment{
		{Name: "dev", Tier: "development", CI: settings.CIApprove, Upstream: up.Name},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Cache.Bump(ctx, pg.ScopeCatalog); err != nil {
		t.Fatal(err)
	}
}

func (f *Fake) record(name string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Kargo answers its version, and nothing else, over a POST.
		version := strings.HasSuffix(r.URL.Path, "/GetVersionInfo")
		f.mu.Lock()
		line := name + " " + r.Method + " " + r.URL.Path
		f.requests = append(f.requests, line)
		if r.Method != http.MethodGet && !version {
			f.writes = append(f.writes, line)
		}
		if r.URL.Query().Has("refresh") {
			f.refreshes++
		}
		var wait time.Duration
		if f.stall != nil {
			wait = f.stall(line)
		}
		f.mu.Unlock()
		time.Sleep(wait)
		next(w, r)
	}
}

func reply(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

type obj = map[string]any

func (f *Fake) argo(w http.ResponseWriter, r *http.Request) {
	const apps = "/api/v1/applications"
	hourAgo := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	resources := []obj{
		{"group": "apps", "version": "v1", "kind": "Deployment", "namespace": "acme-dev", "name": "cart"},
		{"group": "argoproj.io", "version": "v1alpha1", "kind": "Rollout", "namespace": "acme-dev", "name": "cart"},
	}
	f.mu.Lock()
	if f.twin {
		resources = append(resources, obj{"group": "argoproj.io", "version": "v1alpha1", "kind": "Rollout", "namespace": "acme-dev", "name": "cart-2"})
	}
	f.mu.Unlock()
	app := func(name string) obj {
		return obj{
			"metadata": obj{"name": name, "annotations": obj{"kargo.akuity.io/authorized-stage": "acme:dev"}},
			"spec": obj{"destination": obj{"namespace": "acme-dev"},
				"source": obj{"repoURL": "https://git.example.com/acme/deploy.git", "path": "cart/dev", "targetRevision": "main"}},
			"status": obj{
				"sync": obj{"status": "OutOfSync", "revision": "abc1234"}, "health": obj{"status": "Healthy"},
				"summary":        obj{"images": []string{Image + ":v1"}},
				"reconciledAt":   time.Now().UTC(),
				"operationState": obj{"phase": "Succeeded", "startedAt": hourAgo},
				"resources":      resources},
		}
	}
	switch path := r.URL.Path; {
	case r.Method != http.MethodGet:
		reply(w, obj{})
	case path == "/api/version":
		reply(w, obj{"Version": "v3.6.7"})
	case path == "/api/v1/session/userinfo":
		reply(w, obj{"loggedIn": true, "username": "tide"})
	case path == apps:
		reply(w, obj{"items": []obj{app("cart-dev")}})
	case strings.HasSuffix(path, "/managed-resources"):
		live, target := manifest("v1"), manifest("v2")
		reply(w, obj{"items": []obj{{"group": "apps", "kind": "Deployment", "namespace": "acme-dev", "name": "cart", "modified": true,
			"liveState": live, "normalizedLiveState": live, "targetState": target, "predictedLiveState": target}}})
	case strings.HasSuffix(path, "/resource-tree"):
		reply(w, obj{"nodes": []obj{{"group": "apps", "version": "v1", "kind": "ReplicaSet", "namespace": "acme-dev", "name": "cart-old",
			"parentRefs": []obj{{"kind": "Rollout", "name": "cart"}}}}})
	case strings.HasSuffix(path, "/resource"):
		reply(w, obj{"manifest": resource(r.URL.Query().Get("kind"), hourAgo)})
	case strings.HasPrefix(path, apps+"/"):
		reply(w, app(strings.TrimPrefix(path, apps+"/")))
	default:
		http.NotFound(w, r)
	}
}

func text(v any) string { b, _ := json.Marshal(v); return string(b) }

func pods(tag string) obj {
	return obj{"spec": obj{"containers": []obj{{"name": "cart", "image": Image + ":" + tag}}}}
}

func manifest(tag string) string {
	return text(obj{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": obj{"name": "cart", "namespace": "acme-dev"},
		"spec": obj{"replicas": 2, "template": pods(tag)}})
}

func resource(kind, since string) string {
	switch kind {
	case "Rollout":
		return text(obj{"metadata": obj{"generation": 1},
			"spec": obj{"replicas": 2, "template": pods("v1"), "strategy": obj{"blueGreen": obj{}}},
			"status": obj{"observedGeneration": "1", "phase": "Paused", "currentPodHash": "new", "stableRS": "old",
				"pauseConditions": []obj{{"reason": "BlueGreenPause", "startTime": since}}}})
	case "ReplicaSet":
		return text(obj{"metadata": obj{"annotations": obj{"scale-down-deadline": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}},
			"spec": obj{"replicas": 2, "template": pods("v1")}, "status": obj{"readyReplicas": 2}})
	}
	return text(obj{"metadata": obj{"generation": 1}, "spec": obj{"replicas": 2, "template": pods("v1")},
		"status": obj{"observedGeneration": 1, "replicas": 2, "updatedReplicas": 2, "readyReplicas": 2, "availableReplicas": 2}})
}

func kargo(w http.ResponseWriter, r *http.Request) {
	origin := obj{"kind": "Warehouse", "name": "cart"}
	image := func(tag, digest string) []obj { return []obj{{"repoURL": Image, "tag": tag, "digest": digest}} }
	stage := obj{"metadata": obj{"name": "dev"},
		"spec": obj{"requestedFreight": []obj{{"origin": origin, "sources": obj{"direct": true}}}},
		"status": obj{"freightHistory": []obj{{"id": "1", "items": obj{"Warehouse/cart": obj{
			"name": FreightB, "origin": origin, "images": image("v2", DigestB)}}}}}}
	switch path := r.URL.Path; {
	case r.Method == http.MethodPost && strings.HasSuffix(path, "/promotions"):
		reply(w, obj{"metadata": obj{"name": "dev.promo"}})
	case r.Method == http.MethodPost:
		reply(w, obj{})
	case strings.HasSuffix(path, "/stages"):
		reply(w, obj{"items": []obj{stage}})
	case strings.Contains(path, "/stages/"):
		reply(w, stage)
	case strings.HasSuffix(path, "/freight"):
		reply(w, obj{"groups": obj{"": obj{"items": []obj{
			{"metadata": obj{"name": FreightA}, "origin": origin, "images": image("v1", DigestA)},
			{"metadata": obj{"name": FreightB}, "origin": origin, "images": image("v2", DigestB)},
		}}}})
	case strings.Contains(path, "/promotions/"):
		reply(w, obj{"metadata": obj{"name": "dev.promo"}, "status": obj{"phase": "Succeeded", "finishedAt": time.Now().UTC()}})
	default:
		reply(w, obj{"items": []obj{}})
	}
}

// git answers as a GitLab holding one Deployment manifest with two replicas.
func git(w http.ResponseWriter, r *http.Request) {
	switch path := r.URL.Path; {
	case r.Method != http.MethodGet:
		reply(w, obj{"id": "c0ffee12", "short_id": "c0ffee12"})
	case strings.Contains(path, "/repository/files/"):
		reply(w, obj{"encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(
			"apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: cart\nspec:\n  replicas: 2\n"))})
	case strings.HasSuffix(path, "/repository/tree"):
		reply(w, []obj{})
	default:
		reply(w, obj{"default_branch": "main"})
	}
}
