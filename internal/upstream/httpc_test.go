package upstream

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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

// Only a refusal, or never having connected, proves that a change was not made.
func TestUnsureUnlessTheUpstreamSaidNo(t *testing.T) {
	var answer atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := int(answer.Load())
		if status == 0 {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for _, tc := range []struct {
		name   string
		url    string
		status int
		want   bool
	}{
		{"accepted", srv.URL, http.StatusOK, false},
		{"refused", srv.URL, http.StatusForbidden, false},
		{"a gateway gave up on it", srv.URL, http.StatusGatewayTimeout, true},
		{"no answer in time", srv.URL, 0, true},
		{"nobody there", gone.URL, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer.Store(int32(tc.status)) //nolint:gosec // an HTTP status
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			err := DoJSON(ctx, NewHTTPClient(false), http.MethodPost, tc.url, nil, map[string]string{}, nil)
			if got := Unsure(err); got != tc.want {
				t.Errorf("Unsure(%v) = %v", err, got)
			}
		})
	}
}
