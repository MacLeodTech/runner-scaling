package dashboard

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// idp is a minimal OpenID provider: discovery and a key set. Tests mint tokens with sign.
type idp struct {
	srv *httptest.Server
	key *rsa.PrivateKey
}

func newIdp(t *testing.T) *idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &idp{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize",
			"token_endpoint": p.srv.URL + "/token", "jwks_uri": p.srv.URL + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *idp) sign(t *testing.T, key *rsa.PrivateKey, claims map[string]any) string {
	t.Helper()
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", "k1"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Signed(s).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (p *idp) claims(aud, email string, verified bool, ttl time.Duration) map[string]any {
	now := time.Now()
	return map[string]any{"iss": p.srv.URL, "aud": aud, "sub": "sub-" + strings.ToLower(email), "email": email, "email_verified": verified,
		"iat": now.Add(-time.Minute).Unix(), "exp": now.Add(ttl).Unix()}
}

func TestEdgeSSO(t *testing.T) {
	p := newIdp(t)
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	_, loopback, _ := net.ParseCIDR("127.0.0.0/8")
	srv, accts, _ := func() (*httptest.Server, *Accounts, string) {
		accts, _, err := OpenAccounts(filepath.Join(t.TempDir(), "users.json"))
		if err != nil {
			t.Fatal(err)
		}
		auth := NewAuth(accts, nil)
		auth.SSO = &SSO{Auth: auth, Cfg: SSOConfig{Issuer: p.srv.URL, ClientID: "own-client", ClientSecret: "s", PublicURL: "http://localhost:8787",
			EmailRoles: map[string]string{"me@example.com": RoleAdmin, "you@example.com": RoleUser}, EdgeAudience: "proxy-client", EdgeProxies: []*net.IPNet{loopback}}}
		if err := auth.SSO.Cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		s := httptest.NewServer((&Server{Name: "t", Tracker: NewTracker(), Guard: noSlots{}, Auth: auth}).Handler())
		t.Cleanup(s.Close)
		return s, accts, ""
	}()
	browser := func() *http.Client {
		jar, _ := cookiejar.New(nil)
		return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	call := func(c *http.Client, token string) *http.Response {
		req, _ := http.NewRequest("GET", srv.URL+"/api/auth/oidc/edge", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		return r
	}
	signedIn := func(c *http.Client) bool {
		r, err := c.Get(srv.URL + "/api/me")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var me meResp
		json.NewDecoder(r.Body).Decode(&me)
		return me.Authenticated
	}

	// A listed address signs in; the account is created with the listed role and no usable password.
	c := browser()
	if r := call(c, p.sign(t, p.key, p.claims("proxy-client", "You@Example.com", true, time.Hour))); r.StatusCode != http.StatusFound || r.Header.Get("Location") != "/" || !signedIn(c) {
		t.Fatalf("valid token: %d %q", r.StatusCode, r.Header.Get("Location"))
	}
	u, ok := accts.Get("you.example.com")
	if !ok || u.Role != RoleUser || u.MustChange {
		t.Fatalf("account: %+v ok=%v", u, ok)
	}
	if _, ok := accts.Authenticate("you.example.com", ""); ok {
		t.Error("an SSO account accepted an empty password")
	}
	// The same person next time is the same account; a role change on the list applies.
	call(browser(), p.sign(t, p.key, p.claims("proxy-client", "you@example.com", true, time.Hour)))
	if n := len(accts.List()); n != 2 { // admin + you
		t.Errorf("accounts after a second sign-in: %d, want 2", n)
	}

	for name, tok := range map[string]string{
		"no token":                "",
		"garbage":                 "not.a.jwt",
		"this app's own audience": p.sign(t, p.key, p.claims("own-client", "me@example.com", true, time.Hour)),
		"some other audience":     p.sign(t, p.key, p.claims("someone-else", "me@example.com", true, time.Hour)),
		"signed by another key":   p.sign(t, other, p.claims("proxy-client", "me@example.com", true, time.Hour)),
		"expired":                 p.sign(t, p.key, p.claims("proxy-client", "me@example.com", true, -time.Hour)),
		"unverified email":        p.sign(t, p.key, p.claims("proxy-client", "me@example.com", false, time.Hour)),
		"address not on the list": p.sign(t, p.key, p.claims("proxy-client", "mallory@example.com", true, time.Hour)),
	} {
		c := browser()
		r := call(c, tok)
		if r.StatusCode != http.StatusFound || !strings.HasPrefix(r.Header.Get("Location"), "/?sso_error=") || signedIn(c) {
			t.Errorf("%s: %d %q signedIn=%v", name, r.StatusCode, r.Header.Get("Location"), signedIn(c))
		}
	}
}

func TestEdgeSSORefusesAnUntrustedPeer(t *testing.T) {
	p := newIdp(t)
	accts, _, _ := OpenAccounts(filepath.Join(t.TempDir(), "users.json"))
	auth := NewAuth(accts, nil)
	_, elsewhere, _ := net.ParseCIDR("203.0.113.0/24") // the test client is 127.0.0.1, which is not here
	auth.SSO = &SSO{Auth: auth, Cfg: SSOConfig{Issuer: p.srv.URL, ClientID: "c", ClientSecret: "s", PublicURL: "http://localhost",
		EmailRoles: map[string]string{"me@example.com": RoleAdmin}, EdgeAudience: "proxy-client", EdgeProxies: []*net.IPNet{elsewhere}}}
	s := httptest.NewServer((&Server{Name: "t", Tracker: NewTracker(), Guard: noSlots{}, Auth: auth}).Handler())
	defer s.Close()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("GET", s.URL+"/api/auth/oidc/edge", nil)
	req.Header.Set("Authorization", "Bearer "+p.sign(t, p.key, p.claims("proxy-client", "me@example.com", true, time.Hour)))
	r, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if r.StatusCode != http.StatusFound || !strings.Contains(r.Header.Get("Location"), "sso_error") || len(r.Cookies()) != 0 {
		t.Errorf("untrusted peer: %d %q cookies=%d", r.StatusCode, r.Header.Get("Location"), len(r.Cookies()))
	}
}

func TestSSOConfigRefusesUnsafeSetups(t *testing.T) {
	ok := SSOConfig{Issuer: "https://accounts.google.com", ClientID: "c", ClientSecret: "s", PublicURL: "https://r.example.com", EmailRoles: map[string]string{"a@b.co": RoleAdmin}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*SSOConfig){
		"no allow-list":        func(c *SSOConfig) { c.EmailRoles = nil },
		"http issuer":          func(c *SSOConfig) { c.Issuer = "http://idp.example.com" },
		"no secret":            func(c *SSOConfig) { c.ClientSecret = "" },
		"http public url":      func(c *SSOConfig) { c.PublicURL = "http://r.example.com" },
		"edge without proxies": func(c *SSOConfig) { c.EdgeAudience = "p" },
		"unknown role":         func(c *SSOConfig) { c.EmailRoles = map[string]string{"a@b.co": "root"} },
	} {
		c := ok
		mut(&c)
		if c.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEdgeOnlyNeedsNoClientSecret(t *testing.T) {
	_, loopback, _ := net.ParseCIDR("127.0.0.0/8")
	cfg := SSOConfig{Issuer: "https://accounts.example", ClientID: "c", PublicURL: "https://runner.example",
		EmailRoles: map[string]string{"me@example.com": RoleAdmin}}
	if err := cfg.Validate(); err == nil {
		t.Fatal("a browser flow without a secret was accepted")
	}
	cfg.EdgeAudience, cfg.EdgeProxies = "proxy-client", []*net.IPNet{loopback}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("proxy-only setup refused: %v", err)
	}
	mux := http.NewServeMux()
	(&SSO{Cfg: cfg}).routes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/api/auth/config", nil))
	body := rec.Body.String()
	if !strings.Contains(body, "/api/auth/oidc/edge") || strings.Contains(body, "/api/auth/oidc/login") {
		t.Fatalf("config should offer the edge route only: %s", body)
	}
}
