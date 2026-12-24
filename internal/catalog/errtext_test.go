package catalog

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"tide/internal/settings"
)

// The status of an upstream is shown to everybody who may see its services.
func TestUpstreamStatusHidesAddresses(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/applications" && r.Header.Get("Authorization") == "Bearer good" {
			_, _ = w.Write([]byte(`{"items":[{"metadata":{"name":"cart-dev"},"spec":{"destination":{"namespace":"acme-dev"}},
				"status":{"summary":{"images":["registry.example.com/acme/cart:v1"]},"resources":[{"kind":"Deployment","name":"cart"}]}}]}`))
			return
		}
		http.Error(w, "10.0.0.7 refused token: hunter2", http.StatusBadGateway)
	}))
	t.Cleanup(down.Close)
	core, logs := observer.New(zapcore.WarnLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	check := func(where, text string) {
		t.Helper()
		if !strings.Contains(text, "HTTP 502") {
			t.Errorf("%s lost the status: %q", where, text)
		}
		for _, l := range []string{"http://", "127.0.0.1", "10.0.0.7", "hunter2"} {
			if strings.Contains(text, l) {
				t.Errorf("%s has %q: %s", where, l, text)
			}
		}
	}
	up := settings.Upstream{Name: "acme", ArgoCDURL: down.URL, ArgoCDToken: "bad", KargoURL: down.URL, KargoToken: "bad", RegistryURL: down.URL}
	st, _ := (&Hub{}).buildUpstream(context.Background(), Build(up, []string{"dev"}), settings.Catalog{})
	check("argocdError", st.ArgoCDError)
	check("kargoError", st.KargoError)

	// The registry is asked only about services that were listed.
	up.ArgoCDToken = "good"
	st, _ = (&Hub{}).buildUpstream(context.Background(), Build(up, []string{"dev"}), settings.Catalog{})
	check("registryError", st.RegistryError)

	named := 0
	for _, e := range logs.FilterMessage("full error text").All() {
		f := e.ContextMap()
		if s := f["error"].(string); f["upstream"] == "acme" && strings.Contains(s, down.URL) && !strings.Contains(s, "hunter2") {
			named++
		}
	}
	if named < 2 {
		t.Errorf("%d log lines name the upstream and its address, want both errors", named)
	}
	reg := logs.FilterMessage("catalog: image metadata unavailable").All()
	if len(reg) != 1 || !strings.Contains(reg[0].ContextMap()["error"].(string), down.URL) {
		t.Errorf("registry log lines %v do not have the address", reg)
	}
}
