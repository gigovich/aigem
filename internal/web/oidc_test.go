package web

import (
	"bufio"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

type fakeIDP struct {
	*httptest.Server
	key *rsa.PrivateKey
}

func newRSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func fakeIssuer(t *testing.T) *fakeIDP {
	t.Helper()
	idp := &fakeIDP{key: newRSAKey(t)}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer":                                idp.URL,
			"jwks_uri":                              idp.URL + "/keys",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{
			{Key: &idp.key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"},
		}})
	})
	idp.Server = httptest.NewServer(mux)
	t.Cleanup(idp.Close)
	return idp
}

func (idp *fakeIDP) claims() map[string]any {
	now := time.Now()
	return map[string]any{
		"iss": idp.URL,
		"aud": []string{"client-1", "project-9"},
		"azp": "client-1",
		"sub": "user-1",
		"exp": now.Add(time.Hour).Unix(),
		"iat": now.Unix(),
	}
}

func (idp *fakeIDP) sign(t *testing.T, override map[string]any) string {
	t.Helper()
	return signWith(t, idp.key, idp.claims(), override)
}

func signWith(t *testing.T, key *rsa.PrivateKey, claims, override map[string]any) string {
	t.Helper()
	maps.Copy(claims, override)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key},
		(&jose.SignerOptions{}).WithHeader("kid", "k1").WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jws.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func oidcServer(t *testing.T, idp *fakeIDP, cfg Config) *Server {
	t.Helper()
	cfg.OIDC = &OIDCConfig{Issuer: idp.URL, ClientID: "client-1", Allow: []string{"user-1"}}
	return newTestServer(t, cfg)
}

func metaStatus(t *testing.T, srv *Server, prepare func(*http.Request)) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.Base()+"api/meta", nil)
	if err != nil {
		t.Fatal(err)
	}
	prepare(req)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

func bearer(tok string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tok) }
}

func TestOIDCAllowsListedSubject(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	if got := metaStatus(t, srv, bearer(idp.sign(t, nil))); got != http.StatusOK {
		t.Fatalf("status = %d, want 200", got)
	}
}

func TestOIDCRefusesSubjectNotAllowed(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	tok := idp.sign(t, map[string]any{"sub": "user-2"})
	if got := metaStatus(t, srv, bearer(tok)); got != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", got)
	}
}

func TestOIDCRefusesOtherAudience(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	tok := idp.sign(t, map[string]any{"aud": []string{"client-2"}})
	if got := metaStatus(t, srv, bearer(tok)); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
}

func TestOIDCRefusesOtherAuthorizedParty(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	tok := idp.sign(t, map[string]any{"aud": []string{"client-1", "client-2"}, "azp": "client-2"})
	if got := metaStatus(t, srv, bearer(tok)); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
}

func TestOIDCRefusesExpiredToken(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	tok := idp.sign(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()})
	if got := metaStatus(t, srv, bearer(tok)); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
}

func TestOIDCRefusesWrongSignature(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	tok := signWith(t, newRSAKey(t), idp.claims(), nil)
	if got := metaStatus(t, srv, bearer(tok)); got != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", got)
	}
}

func TestOIDCIgnoresTokenAndCookie(t *testing.T) {
	idp := fakeIssuer(t)
	file := filepath.Join(t.TempDir(), "cookies.json")
	old := newTestServer(t, Config{CookieFile: file})
	c := exchange(t, old)
	_ = old.Close()

	srv := oidcServer(t, idp, Config{CookieFile: file})
	if got := metaStatus(t, srv, func(r *http.Request) { r.AddCookie(c) }); got != http.StatusUnauthorized {
		t.Errorf("an old cookie answered %d, want 401", got)
	}
	req, err := http.NewRequest(http.MethodGet, srv.Base()+"api/meta?token="+srv.token, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("?token= answered %d, want 401", res.StatusCode)
	}

	res = exchangeWith(t, srv, bearer(idp.sign(t, nil)))
	if res.StatusCode != http.StatusNoContent {
		t.Errorf("the session exchange answered %d, want 204", res.StatusCode)
	}
	if h := res.Header.Get("Set-Cookie"); h != "" {
		t.Errorf("the session exchange set a cookie: %q", h)
	}
}

func TestOIDCGuardsWebsocketUpgrade(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	conn, err := net.Dial("tcp", srv.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, err = conn.Write([]byte("GET /api/socket HTTP/1.1\r\nHost: " + srv.Addr().String() +
		"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Version: 13\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("upgrade with no Authorization answered %d, want 401", res.StatusCode)
	}
}

func TestOIDCNeedsAnAllowList(t *testing.T) {
	idp := fakeIssuer(t)
	srv, err := New(withBackend(Config{OIDC: &OIDCConfig{Issuer: idp.URL, ClientID: "client-1"}}))
	if err == nil {
		_ = srv.Close()
		t.Fatal("New accepted an OIDC config with no allow list")
	}
}

func TestOIDCPrintsNoToken(t *testing.T) {
	idp := fakeIssuer(t)
	srv := oidcServer(t, idp, Config{})
	if u := srv.SignInURL(); strings.Contains(u, "token=") {
		t.Fatalf("SignInURL = %q, carries a token", u)
	}
}

func signOutGet(t *testing.T, srv *Server, prepare func(*http.Request)) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, srv.Base()+"api/auth/sign-out", nil)
	if err != nil {
		t.Fatal(err)
	}
	prepare(req)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res
}

func TestSignOutRouteRedirects(t *testing.T) {
	srv := oidcServer(t, fakeIssuer(t), Config{SignOutURL: "/oauth2/sign_out?rd=x"})
	res := signOutGet(t, srv, func(*http.Request) {})
	if res.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", res.StatusCode)
	}
	if got := res.Header.Get("Location"); got != "/oauth2/sign_out?rd=x" {
		t.Fatalf("Location = %q", got)
	}
}

func TestSignOutRouteWithoutURL(t *testing.T) {
	srv := oidcServer(t, fakeIssuer(t), Config{})
	if got := signOutGet(t, srv, func(*http.Request) {}).StatusCode; got != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", got)
	}
}

func TestSignOutRouteChecksHost(t *testing.T) {
	srv := oidcServer(t, fakeIssuer(t), Config{SignOutURL: "/oauth2/sign_out"})
	res := signOutGet(t, srv, func(r *http.Request) { r.Host = "evil.test" })
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", res.StatusCode)
	}
}
