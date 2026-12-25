// Package upstream is the only place Tide talks to external systems (Kargo,
// Argo CD, registries). Tide never talks to a Kubernetes API directly.
package upstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tide/internal/errtext"
	"tide/internal/metrics"
)

// HTTPError keeps the request's address and the upstream's own words: the log
// needs both to search by. That makes Error() text for the log only; whatever
// is stored, answered or sent goes through errtext first. Build it with
// NewHTTPError, so that not even the log gets a credential.
type HTTPError struct {
	Method string
	URL    string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.URL, e.Status, strings.TrimSpace(e.Body))
}

// maxErrorBody bounds what is kept of a refusal: registries send whole pages.
const maxErrorBody = 8 << 10

// NewHTTPError is the error for a refused req. url is given apart from req
// because a webhook's own path is a credential its caller has to hide. What
// the request authenticated with is removed by value: an upstream may quote
// it back, and an opaque token has no shape to recognise it by.
func NewHTTPError(req *http.Request, url string, status int, body string) *HTTPError {
	var sent []string
	for _, h := range []string{"Authorization", "Private-Token"} {
		for _, v := range req.Header.Values(h) {
			if _, cred, ok := strings.Cut(v, " "); ok {
				v = cred
			}
			sent = append(sent, v)
		}
	}
	if _, password, ok := req.BasicAuth(); ok {
		sent = append(sent, password)
	}
	for _, v := range sent {
		if v != "" {
			body = strings.ReplaceAll(body, v, "[redacted]")
		}
	}
	body = errtext.Secrets(body)
	if len(body) > maxErrorBody {
		body = strings.ToValidUTF8(body[:maxErrorBody], "")
	}
	return &HTTPError{Method: req.Method, URL: url, Status: status, Body: body}
}

// Unsure reports whether a change whose request ended in err may have been
// made all the same. Only an upstream's own refusal, or a connection that was
// never made, says it was not; a deadline says nothing about the other end.
func Unsure(err error) bool {
	var he *HTTPError
	var op *net.OpError
	switch {
	case err == nil:
		return false
	case errors.As(err, &he):
		return he.Status >= http.StatusInternalServerError
	case errors.As(err, &op) && op.Op == "dial":
		return false
	}
	return true
}

func NewHTTPClient(insecure bool) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if insecure {
		// Opt-in per upstream, for internal endpoints with self-signed certs.
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit admin setting
	}
	return &http.Client{Transport: measured{tr}, Timeout: 30 * time.Second}
}

// measured counts every upstream call: how many, how slow, how they ended.
// Labels stay bounded (host and method, not the path).
type measured struct{ next http.RoundTripper }

func (m measured) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := m.next.RoundTrip(req)
	outcome := "error"
	switch {
	case err != nil && errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case err == nil:
		outcome = strconv.Itoa(resp.StatusCode)
	}
	metrics.Upstream(req.URL.Host, req.Method, outcome, time.Since(start))
	return resp, err
}

// ReadOnly makes c refuse, with why, every request that is not a GET, and
// every GET that deny names. It is the last line under a client opened for
// reading: whatever the code above forgot to check, no change leaves Tide.
func ReadOnly(c *http.Client, why error, deny func(*http.Request) bool) *http.Client {
	ro := *c
	ro.Transport = readOnly{next: c.Transport, why: why, deny: deny}
	return &ro
}

type readOnly struct {
	next http.RoundTripper
	why  error
	deny func(*http.Request) bool // nil: every GET only reads
}

type refusedError struct{ error }

func (e refusedError) Unwrap() error { return e.error }

func (g readOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || g.deny != nil && g.deny(req) {
		if req.Body != nil {
			_ = req.Body.Close() // the RoundTripper contract, on errors too
		}
		return nil, refusedError{g.why}
	}
	return g.next.RoundTrip(req)
}

// DoJSON sends in (if non-nil) as JSON and decodes the response into out.
func DoJSON(ctx context.Context, c *http.Client, method, url string, header http.Header, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		// http.Client wraps it with the full URL, and this one is shown to
		// people who may not know the upstream's address.
		var refused refusedError
		if errors.As(err, &refused) {
			return refused.error
		}
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return NewHTTPError(req, url, resp.StatusCode, string(b))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
