package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The error text reaches the log whole, so what the request authenticated
// with must be gone from it even when it looks like any other word.
func TestHTTPErrorDropsWhatTheRequestSent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, password, _ := r.BasicAuth()
		http.Error(w, "refused "+r.Header.Get("Authorization")+" "+r.Header.Get("Private-Token")+" "+password+" at 10.0.0.7", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	basic, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	basic.SetBasicAuth("bob", "opensesame")
	for name, h := range map[string]http.Header{
		"bearer":  {"Authorization": {"Bearer deadbeefdeadbeef"}},
		"private": {"Private-Token": {"deadbeefdeadbeef"}},
		"basic":   basic.Header,
	} {
		err := DoJSON(context.Background(), srv.Client(), http.MethodGet, srv.URL+"/x", h, nil, nil)
		if err == nil {
			t.Fatal("a 403 is an error")
		}
		msg := err.Error()
		for _, l := range []string{"deadbeef", "opensesame", strings.TrimPrefix(basic.Header.Get("Authorization"), "Basic ")} {
			if strings.Contains(msg, l) {
				t.Errorf("%s: %q still in %q", name, l, msg)
			}
		}
		for _, w := range []string{srv.URL + "/x", "HTTP 403", "10.0.0.7"} {
			if !strings.Contains(msg, w) {
				t.Errorf("%s: %q missing from %q", name, w, msg)
			}
		}
	}
}

func TestHTTPErrorBodyIsBounded(t *testing.T) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://registry.example.com", nil)
	if n := len(NewHTTPError(req, "u", 500, strings.Repeat("错", maxErrorBody)).Body); n > maxErrorBody {
		t.Errorf("kept %d bytes, limit is %d", n, maxErrorBody)
	}
}
