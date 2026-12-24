package v1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"tide/internal/audit"
	"tide/internal/server/api/errcode"
	"tide/internal/server/api/respond"
	"tide/internal/settings"
	"tide/internal/upstream"
)

// Every way an answer carries an upstream's error: as the failure itself, as
// a note inside an answer that succeeded, and as data.error on settings.
func TestAnswersHideTheUpstreamsAddress(t *testing.T) {
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://kargo.example.com/v1beta1/projects", nil)
	err := fmt.Errorf("Deployment/cart: %w", upstream.NewHTTPError(req, req.URL.String(), http.StatusForbidden, "10.0.0.7 refused token: hunter2"))
	ctx := audit.WithMeta(context.Background(), audit.Meta{RequestID: "req-1"})
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "10.0.0.7 refused token: hunter2", http.StatusForbidden)
	}))
	t.Cleanup(down.Close)

	for name, answer := range map[string]func() string{
		"failure": func() string {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
			c.Set("request_id", "req-1")
			respond.Fail(c, err)
			var env struct {
				Code errcode.Code `json:"code"`
				Msg  string       `json:"msg"`
			}
			if e := json.Unmarshal(w.Body.Bytes(), &env); e != nil || env.Code != errcode.UpstreamError {
				t.Fatalf("answer %s, %v", w.Body, e)
			}
			return env.Msg
		},
		"note":       func() string { return respond.Text(ctx, err) },
		"data.error": func() string { return publicError(ctx, err) },
		"check": func() string {
			return testUpstream(ctx, settings.Upstream{Name: "acme", ArgoCDURL: down.URL, ArgoCDToken: fakeToken}).Checks[0].Detail
		},
	} {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			defer zap.ReplaceGlobals(zap.New(core))()
			msg := answer()
			if !strings.Contains(msg, "HTTP 403") {
				t.Errorf("lost the status: %q", msg)
			}
			for _, l := range []string{"http://", "https://", "example.com", "127.0.0.1", "10.0.0.7", "hunter2"} {
				if strings.Contains(msg, l) {
					t.Errorf("has %q: %s", l, msg)
				}
			}
			if logs.Len() == 0 {
				t.Fatal("the full text is not in the log")
			}
			f := logs.All()[0].ContextMap()
			if s := f["error"].(string); f["request_id"] != "req-1" || !strings.Contains(s, "10.0.0.7") || strings.Contains(s, "hunter2") {
				t.Errorf("logged %v", f)
			}
		})
	}
}
