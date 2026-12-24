package gitea

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"tide/internal/upstream/repo"
)

// The floor under a commit sent without a Writer: it does not leave Tide.
func TestAClientOpenedForReadingCannotCommit(t *testing.T) {
	writes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if r.URL.Query().Has("recursive") {
			_, _ = w.Write([]byte(`{"tree":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"default_branch":"main"}`))
	}))
	defer srv.Close()
	files := []repo.File{{Path: "a.yaml", Content: "a: 1"}}
	if _, err := (&Writer{New(srv.URL, "acme/apps", "t", false)}).Push(context.Background(), "main", "m", files, nil); !errors.Is(err, repo.ErrReadOnly) {
		t.Errorf("got %v, want ErrReadOnly", err)
	}
	if writes != 0 {
		t.Errorf("%d commits sent", writes)
	}
	if _, err := NewWriter(srv.URL, "acme/apps", "t", false).Push(context.Background(), "main", "m", files, nil); err != nil || writes != 1 {
		t.Errorf("a Writer sent %d commits, err %v; the case proves nothing", writes, err)
	}
}
