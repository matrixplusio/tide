package auth_test

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"tide/internal/audit"
	"tide/internal/auth"
	"tide/internal/settings"
	"tide/internal/store/pg"
)

const clientID = "tide"

// idp is a minimal identity provider: discovery, keys and a token endpoint
// that hands out whatever ID token the test put in idToken. Tokens are built
// by hand, so the library under test does not also produce its own input.
type idp struct {
	*httptest.Server
	key       *rsa.PrivateKey
	idToken   string
	challenge string
	exchanges int
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func newIDP(t *testing.T, bits int) *idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{key: key}
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{
			"issuer": p.URL, "authorization_endpoint": p.URL + "/authorize", "token_endpoint": p.URL + "/token",
			"jwks_uri": p.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, map[string]any{"keys": []any{map[string]string{
			"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "k1",
			"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		p.exchanges++
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if r.FormValue("code") != "the-code" || b64(sum[:]) != p.challenge {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		reply(w, map[string]any{"access_token": "at", "token_type": "Bearer", "id_token": p.idToken})
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// token signs claims with sign, under the given alg.
func token(t *testing.T, alg string, claims map[string]any, sign func(input []byte) []byte) string {
	t.Helper()
	h, _ := json.Marshal(map[string]string{"alg": alg, "kid": "k1", "typ": "JWT"})
	c, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	input := b64(h) + "." + b64(c)
	return input + "." + b64(sign([]byte(input)))
}

func rs256(t *testing.T, key *rsa.PrivateKey) func([]byte) []byte {
	return func(input []byte) []byte {
		sum := sha256.Sum256(input)
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
}

func useIDP(t *testing.T, a *auth.Service, p *idp) {
	t.Helper()
	ctx := context.Background()
	err := a.PG.Tx(ctx, func(tx *pg.Store) error {
		return a.Settings.Save(ctx, tx, audit.Actor{Sub: "test"}, settings.SectionOIDC, &settings.OIDC{
			Issuer: p.URL, ClientID: clientID, ClientSecret: "s", RedirectURL: "https://tide.example.com/auth/callback",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	a.ResetProvider()
}

// signIn walks the whole flow. mint gets claims that would be accepted and
// returns the ID token the IdP answers with.
func signIn(t *testing.T, a *auth.Service, p *idp, mint func(claims map[string]any) string) (*auth.User, *auth.Session, string, error) {
	t.Helper()
	ctx := ctxFrom("10.0.0.1")
	to, flow, err := a.SSOStart(ctx, "/releases")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(to)
	if err != nil {
		t.Fatal(err)
	}
	p.challenge = u.Query().Get("code_challenge")
	now := time.Now()
	p.idToken = mint(map[string]any{
		"iss": p.URL, "aud": clientID, "sub": "alice-1", "name": "alice", "email": "alice@example.com",
		"groups": []string{"ops"}, "nonce": u.Query().Get("nonce"),
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
	return a.SSOFinish(ctx, flow, url.Values{"state": {u.Query().Get("state")}, "code": {"the-code"}})
}

func TestSSOSignsInWithAValidToken(t *testing.T) {
	for name, bits := range map[string]int{"2048-bit key": 2048, "4096-bit key": 4096} {
		t.Run(name, func(t *testing.T) {
			a := service(t)
			p := newIDP(t, bits)
			useIDP(t, a, p)
			u, sess, back, err := signIn(t, a, p, func(c map[string]any) string { return token(t, "RS256", c, rs256(t, p.key)) })
			if err != nil {
				t.Fatal(err)
			}
			if u.Sub != "alice-1" || u.Method != auth.MethodOIDC || back != "/releases" {
				t.Fatalf("user %+v, return %q", u, back)
			}
			if got := a.UserFromToken(context.Background(), sess.Token); got == nil || got.Sub != "alice-1" {
				t.Fatalf("the session does not lead back to the user: %+v", got)
			}
		})
	}
}

func TestSSORefusesATokenItCannotTrust(t *testing.T) {
	a := service(t)
	p := newIDP(t, 2048)
	useIDP(t, a, p)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	with := func(k string, v any) func(map[string]any) string {
		return func(c map[string]any) string {
			c[k] = v
			return token(t, "RS256", c, rs256(t, p.key))
		}
	}
	cases := map[string]func(map[string]any) string{
		"signed by another key": func(c map[string]any) string { return token(t, "RS256", c, rs256(t, other)) },
		"unsigned":              func(c map[string]any) string { return token(t, "none", c, func([]byte) []byte { return nil }) },
		"public key used as a shared secret": func(c map[string]any) string {
			return token(t, "HS256", c, func(input []byte) []byte {
				m := hmac.New(sha256.New, p.key.N.Bytes())
				m.Write(input)
				return m.Sum(nil)
			})
		},
		"for another client":  with("aud", "someone-else"),
		"from another issuer": with("iss", "https://idp.example.com"),
		"expired":             with("exp", time.Now().Add(-time.Hour).Unix()),
		"for another sign-in": with("nonce", "not-this-one"),
	}
	for name, mint := range cases {
		t.Run(name, func(t *testing.T) {
			before := p.exchanges
			_, sess, _, err := signIn(t, a, p, mint)
			if !errors.Is(err, auth.ErrLoginFailed) || sess != nil {
				t.Fatalf("session %v, err %v", sess, err)
			}
			// Otherwise the refusal says nothing about the token.
			if p.exchanges != before+1 {
				t.Fatal("the token was never fetched")
			}
		})
	}
}
