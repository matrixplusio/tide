package v1

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"tide/internal/ci"
)

const harborDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func harborBody(resources string) string {
	return `{"type":"PUSH_ARTIFACT","occur_at":1766080000,"operator":"robot$push",
	"event_data":{"resources":[` + resources + `],
	"repository":{"name":"cart","namespace":"acme","repo_full_name":"acme/cart","repo_type":"private"}}}`
}

func res(digest, tag, url string) string {
	return `{"digest":"` + digest + `","tag":"` + tag + `","resource_url":"` + url + `"}`
}

func readEvent(t *testing.T, body string) (*harborEvent, error) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/ci/registry", bytes.NewBufferString(body))
	return readHarborEvent(c)
}

// Harbor's payload carries much more than Tide reads; none of it may be
// refused for being there.
func TestHarborEventReadsThePush(t *testing.T) {
	ev, err := readEvent(t, harborBody(res(harborDigest, "20261219010203-abc", "harbor.example.com/acme/cart:20261219010203-abc")))
	if err != nil {
		t.Fatal(err)
	}
	pushes, err := ev.pushes()
	if err != nil {
		t.Fatal(err)
	}
	want := ci.Push{Image: "harbor.example.com/acme/cart", Tag: "20261219010203-abc", Digest: harborDigest}
	if len(pushes) != 1 || pushes[0] != want {
		t.Fatalf("pushes = %+v", pushes)
	}
}

func TestHarborEventRefusesWhatItCannotTrust(t *testing.T) {
	ok := "harbor.example.com/acme/cart:v1"
	many := strings.TrimSuffix(strings.Repeat(res(harborDigest, "v1", ok)+",", maxRegistryResources+1), ",")
	for name, body := range map[string]string{
		"no resources":     harborBody(""),
		"too many":         harborBody(many),
		"bad digest":       harborBody(res("sha256:short", "v1", ok)),
		"bad tag":          harborBody(res(harborDigest, "v1;rm", "harbor.example.com/acme/cart:v1;rm")),
		"url not for tag":  harborBody(res(harborDigest, "v1", "harbor.example.com/acme/cart:v2")),
		"url without path": harborBody(res(harborDigest, "v1", "cart:v1")),
		"url with scheme":  harborBody(res(harborDigest, "v1", "https://harbor.example.com/acme/cart:v1")),
		"url uppercase":    harborBody(res(harborDigest, "v1", "Harbor.example.com/acme/cart:v1")),
	} {
		ev, err := readEvent(t, body)
		if err == nil {
			_, err = ev.pushes()
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, body := range map[string]string{
		"duplicate type": `{"type":"PUSH_ARTIFACT","type":"DELETE_ARTIFACT"}`,
		"too big":        `{"type":"PUSH_ARTIFACT","x":"` + strings.Repeat("a", maxRegistryBody) + `"}`,
		"not json":       `type=PUSH_ARTIFACT`,
	} {
		if _, err := readEvent(t, body); err == nil {
			t.Errorf("%s: read", name)
		}
	}
}

// A push by digest alone has nothing a warehouse could select it by.
func TestHarborEventSkipsAnUntaggedPush(t *testing.T) {
	ev, err := readEvent(t, harborBody(res(harborDigest, "", "harbor.example.com/acme/cart@"+harborDigest)))
	if err != nil {
		t.Fatal(err)
	}
	if pushes, err := ev.pushes(); err != nil || len(pushes) != 0 {
		t.Fatalf("pushes = %+v, %v", pushes, err)
	}
}
