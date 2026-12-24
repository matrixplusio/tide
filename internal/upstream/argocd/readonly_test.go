package argocd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// Everything above the transport is skipped here on purpose: a request that
// asked nobody still must not leave Tide for a read-only upstream, whatever
// the method that sends it is called.
func TestAReadOnlyClientSendsNothingThatChangesOrRefreshes(t *testing.T) {
	ctx := context.Background()
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.RequestURI())
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	why := errors.New("upstream acme: read-only")
	const app = "/api/v1/applications/cart-dev"
	requests := map[string]func(c *Client) error{
		"sync": func(c *Client) error { return (&Writer{c}).Sync(ctx, "cart-dev", "", false) },
		"action": func(c *Client) error {
			return (&Writer{c}).RunResourceAction(ctx, "cart-dev", "apps", "v1", "Deployment", "acme-dev", "cart", "restart")
		},
		"built by hand": func(c *Client) error {
			u, err := url.Parse(c.baseURL + app + "/sync")
			if err != nil {
				return err
			}
			resp, err := c.http.Do((&http.Request{Method: http.MethodPost, URL: u, Header: http.Header{}}).WithContext(ctx))
			if err == nil {
				_ = resp.Body.Close()
			}
			return err
		},
		"refresh":         func(c *Client) error { return c.Refresh(ctx, "cart-dev") },
		"hard refresh":    func(c *Client) error { return c.get(ctx, app, url.Values{"refresh": {"hard"}}, nil) },
		"refresh in path": func(c *Client) error { return c.get(ctx, app+"?a=b&refresh=hard", nil, nil) },
		"refresh escaped": func(c *Client) error { return c.get(ctx, app+"?%72efresh=hard", nil, nil) },
		"unreadable":      func(c *Client) error { return c.get(ctx, app+"?a=%zz&refresh=hard", nil, nil) },
	}
	for name, send := range requests {
		t.Run(name, func(t *testing.T) {
			got = nil
			err := send(NewReadOnly(srv.URL, "t0ken", false, why))
			if !errors.Is(err, why) {
				t.Errorf("got %v, want the refusal", err)
			}
			// Only DoJSON strips what http.Client adds.
			if name != "built by hand" && err != nil && strings.Contains(err.Error(), "127.0.0.1") {
				t.Errorf("%q carries the upstream's address", err)
			}
			if len(got) != 0 {
				t.Errorf("sent %v", got)
			}
			if err := send(New(srv.URL, "t0ken", false)); err != nil || len(got) != 1 {
				t.Errorf("an upstream that takes changes: sent %v, err %v; the case proves nothing", got, err)
			}
		})
	}

	// What is left: reading, and the refresh a pushed scale waits on.
	got = nil
	c := NewReadOnly(srv.URL, "t0ken", false, why)
	if _, err := c.GetApplication(ctx, "cart-dev"); err != nil {
		t.Errorf("read: %v", err)
	}
	if err := c.RefreshPushed(ctx, "cart-dev"); err != nil {
		t.Errorf("refresh after a push: %v", err)
	}
	if len(got) != 2 || got[1] != "GET "+app+"?refresh=normal" {
		t.Errorf("sent %v, want the read and one refresh", got)
	}
}
