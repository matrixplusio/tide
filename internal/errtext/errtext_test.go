package errtext

import (
	"strings"
	"testing"
	"unicode/utf8"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// Put together here so that no line of this file looks like a credential.
var (
	mixed = "Zx9" + strings.Repeat("aB3dE", 8)
	token = "eyJ" + "hbGciOiJub25l." + "eyJzdWIiOiJ4In0" + ".c2ln"
)

func TestPublicHidesAddresses(t *testing.T) {
	for in, want := range map[string]string{
		`GET https://argocd.example.com/api/v1/applications/cart-dev/resource?group=apps&name=cart: HTTP 404: 404 page not found`: `GET [address]: HTTP 404: 404 page not found`,
		`Get "http://10.0.0.7:8080/v1beta1/projects": dial tcp 10.0.0.7:8080: connect: connection refused`:                        `Get "[address]": dial tcp [address]: connect: connection refused`,
		`dial tcp: lookup argocd on 10.0.0.10:53: no such host`:                                                                   `dial tcp: lookup [address]: no such host`,
		`dial tcp: lookup kargo-api: no such host`:                                                                                `dial tcp: lookup [address]: no such host`,
		`dial tcp [fd00::7]:443: i/o timeout`:                                                                                     `dial tcp [address]: i/o timeout`,
		`peer fe80::1: gone`:                                                                                                      `peer [address]: gone`,
		`pull registry.example.com:5000/acme/cart:1.2: denied`:                                                                    `pull [address]/acme/cart:1.2: denied`,
		`no route to argocd-server.argocd.svc.cluster.local.`:                                                                     `no route to [address].`,
		`certificate is valid for example.com, not kargo.acme.internal`:                                                           `certificate is valid for [address], not [address]`,
		`{"message":"see https://git.example.com/acme/apps"}`:                                                                     `{"message":"see [address]"}`,
		`next=https%3A%2F%2Fkargo.example.com%2Flogin`:                                                                            `next=https%3A%2F%[address]%2Flogin`,
		"failed to connect to `user=x host=db database=y`":                                                                        "failed to connect to `user=x host=[address] database=y`",
	} {
		if got := Public(in); got != want {
			t.Errorf("Public(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// What Tide and its upstreams say about a failure is mostly dotted names that
// are not hosts; losing those would lose the reason.
func TestPublicKeepsTheRest(t *testing.T) {
	for _, s := range []string{
		"",
		"timed out after 30m0s; still waiting: Deployment/cart: 1 of 3 updated",
		"stage dev already has promotion dev.01kd8x2v3m4n5p6q7r8s9t0abc.46b7619 running",
		"stage dev already has promotion dev.01kd8x2v3m4n5p6q7r8s9t0abc.abcdefa running",
		"current version changed since the release was created: expected sha256:" + strings.Repeat("0a", 32) + ", now none; create a new release",
		"cart/values-dev.yaml was 2 replicas when this release was confirmed and is 4 now; somebody else changed it",
		"cart.yaml:12: mapping values are not allowed",
		`deployments.apps "cart" is forbidden: User "tide" cannot patch resource "rollouts.argoproj.io"`,
		"admission webhook denied: spec.template.spec.containers[0].image: Invalid value at 10:30:05",
		"apps/v1.Deployment cart; v1.4.0-rc.abc and 1.12.7 · main-20261224",
		"registry: bearer challenge without realm: basic authentication required",
		"等待决定超过 1h0m0s；上游只读，未发中止，部署端的发布仍停在半路，需要在部署端人工处理：upstream acme: kargo: not configured for this upstream",
		"Argo CD 还没把副本数同步过来（现在是 2，要 3）",
		`unknown upstream "acme"`,
	} {
		if got := Public(s); got != s {
			t.Errorf("Public changed\n%q to\n%q", s, got)
		}
	}
}

func TestNoFormCarriesACredential(t *testing.T) {
	for _, in := range []string{
		"Authorization: Bearer hunter2hunter2, more",
		`{"headers":{"Authorization":["Basic aHVudGVyMjpodW50ZXIy"]}}`,
		"bad request: bearer hunter2hunter2",
		"Cookie: session=hunter2; other=hunter2",
		"X-Vault-Token: hunter2",
		"https://bob:hunter2@git.example.com/acme",
		"https://git.example.com/acme?private_token=hunter2&x=1",
		`{"password":"hunter2","user":"bob"}`,
		`{\"password\":\"hunter2\"}`,
		"client_secret=hunter2",
		"api-key: hunter2",
		"密码 password：hunter2",
		"token is " + token,
		"token is " + mixed,
		"used gl" + "pat-hunter2hunter2",
		"-----BEGIN RSA PRIV" + "ATE KEY-----\nhunter2\n-----END RSA PRIV" + "ATE KEY-----",
	} {
		for form, got := range map[string]string{"public": Public(in), "log": Secrets(in)} {
			for _, leak := range []string{"hunter2", "aHVudGVy", token, mixed} {
				if strings.Contains(got, leak) {
					t.Errorf("%s form of %q still has it: %q", form, in, got)
				}
			}
		}
	}
	// The log is where the address is looked up.
	const s = "GET https://argocd.example.com/api: HTTP 500"
	if got := Secrets(s); got != s {
		t.Errorf("Secrets(%q) = %q", s, got)
	}
}

func TestPublicIsBoundedAndStable(t *testing.T) {
	exact := strings.Repeat("错", MaxRunes)
	if Public(exact) != exact {
		t.Error("text of exactly the limit was cut")
	}
	for _, s := range []string{
		exact + "误",
		"POST https://kargo.example.com/x: HTTP 502: " + strings.Repeat("<p>gateway at 10.0.0.1 lookup kargo on 10.0.0.2:53: token: abc</p>", 200),
		"password=x https://a.example.com lookup b: host=c",
	} {
		once := Public(s)
		if n := utf8.RuneCountInString(once); n > MaxRunes {
			t.Errorf("%d runes, limit is %d", n, MaxRunes)
		}
		if twice := Public(once); twice != once {
			t.Errorf("applied twice\n got %q\nwant %q", twice, once)
		}
	}
	// Cut after hiding: an address across the limit must not survive in half.
	if got := Public(strings.Repeat("x", MaxRunes-12) + " argocd.example.com"); strings.Contains(got, "argocd") {
		t.Errorf("half an address left: %q", got[len(got)-30:])
	}
}

func TestRecordedLogsWhatItLeavesOut(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	if Recorded("still waiting", zap.Int64("item", 1)); logs.Len() != 0 {
		t.Error("logged a text that is in the record whole")
	}
	Recorded("GET https://argocd.example.com/api: HTTP 401: password=hunter2", zap.Int64("item", 7))
	if logs.Len() != 1 {
		t.Fatalf("%d log lines, want 1", logs.Len())
	}
	f := logs.All()[0].ContextMap()
	if f["item"] != int64(7) || f["error"] != "GET https://argocd.example.com/api: HTTP 401: password=[redacted]" {
		t.Errorf("logged %v", f)
	}
}
