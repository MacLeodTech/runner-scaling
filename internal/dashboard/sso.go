package dashboard

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// SSOConfig turns on sign-in with an OpenID Connect provider (Google, Entra, Keycloak...) next to the local accounts.
// Who may sign in is an explicit list of verified email addresses with a role each: there is no "any account" default.
type SSOConfig struct {
	Issuer, ClientID, ClientSecret string
	PublicURL                      string            // https://runner.example.com: the redirect URI is <PublicURL>/api/auth/oidc/callback
	Name                           string            // button label, e.g. "Google"
	EmailRoles                     map[string]string // lower-case email -> admin | user
	// Edge SSO: the client id of the sign-in proxy (oauth2-proxy) whose forwarded ID token /api/auth/oidc/edge accepts,
	// and the proxies allowed to present one (checked against the TCP peer, never a forwarded header).
	EdgeAudience string
	EdgeProxies  []*net.IPNet
}

// Validate refuses a half-configured setup so a typo cannot leave the door open or unusable.
func (c *SSOConfig) Validate() error {
	if c.Issuer == "" || c.ClientID == "" {
		return errors.New("OIDC needs OIDC_ISSUER and OIDC_CLIENT_ID")
	}
	if c.ClientSecret == "" && c.EdgeAudience == "" {
		return errors.New("OIDC needs OIDC_CLIENT_SECRET (or only OIDC_EDGE_AUDIENCE, for sign-in through the proxy alone)")
	}
	if !strings.HasPrefix(c.Issuer, "https://") && !strings.HasPrefix(c.Issuer, "http://127.0.0.1") && !strings.HasPrefix(c.Issuer, "http://localhost") {
		return errors.New("OIDC_ISSUER must be an https URL")
	}
	if u, err := url.Parse(c.PublicURL); err != nil || u.Host == "" || (u.Scheme != "https" && u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		return errors.New("OIDC needs PUBLIC_URL, the https address people use")
	}
	if len(c.EmailRoles) == 0 {
		return errors.New("OIDC_EMAIL_ROLES must name who may sign in (email=role,...): an empty list would let nobody in")
	}
	for e, r := range c.EmailRoles {
		if !strings.Contains(e, "@") || (r != RoleAdmin && r != RoleUser) {
			return fmt.Errorf("OIDC_EMAIL_ROLES entry %s=%s: want a lower-case email and the role admin or user", e, r)
		}
	}
	if c.EdgeAudience != "" && len(c.EdgeProxies) == 0 {
		return errors.New("OIDC_EDGE_AUDIENCE needs OIDC_EDGE_PROXIES: only the sign-in proxy may present a token")
	}
	return nil
}

// ParseEmailRoles reads "you@example.com=admin,other@example.com=user".
func ParseEmailRoles(spec string) (map[string]string, error) {
	out := map[string]string{}
	for _, f := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		e, role, ok := strings.Cut(f, "=")
		if !ok {
			return nil, fmt.Errorf("%q is not email=role", f)
		}
		out[strings.ToLower(strings.TrimSpace(e))] = strings.TrimSpace(role)
	}
	return out, nil
}

// ParseProxies reads addresses or CIDR ranges separated by commas or spaces.
func ParseProxies(spec string) ([]*net.IPNet, error) {
	var out []*net.IPNet
	for _, f := range strings.FieldsFunc(spec, func(r rune) bool { return r == ',' || r == ' ' || r == '\n' }) {
		if !strings.Contains(f, "/") {
			if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
				f += "/32"
			} else if ip != nil {
				f += "/128"
			}
		}
		_, n, err := net.ParseCIDR(f)
		if err != nil {
			return nil, fmt.Errorf("%q is not an address or CIDR range", f)
		}
		out = append(out, n)
	}
	return out, nil
}

type ssoPending struct {
	nonce, verifier string
	expires         time.Time
}

// SSO is the OpenID Connect sign-in. It reuses Auth's sessions, audit log and lockout; the accounts it signs in are
// ordinary accounts (no password) so roles, the session list and audit all work as for a local login.
type SSO struct {
	Cfg  SSOConfig
	Auth *Auth

	mu       sync.Mutex
	provider *oidc.Provider
	pending  map[string]ssoPending
}

const ssoCookie = "rs_sso"

func (s *SSO) discover(ctx context.Context) (*oidc.Provider, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.provider != nil {
		return s.provider, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(ctx, s.Cfg.Issuer) // retried on the next sign-in if the provider was down
	if err != nil {
		return nil, err
	}
	s.provider = p
	return p, nil
}

func (s *SSO) oauth(p *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{ClientID: s.Cfg.ClientID, ClientSecret: s.Cfg.ClientSecret, Endpoint: p.Endpoint(),
		Scopes: []string{oidc.ScopeOpenID, "email", "profile"}, RedirectURL: strings.TrimRight(s.Cfg.PublicURL, "/") + "/api/auth/oidc/callback"}
}

func rnd() string { b := make([]byte, 16); _, _ = rand.Read(b); return hex.EncodeToString(b) }

func ssoFail(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, "/?sso_error="+url.QueryEscape(msg), http.StatusFound)
}

// routes registers the sign-in endpoints; all are open paths because they establish the session themselves.
func (s *SSO) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/auth/config", func(w http.ResponseWriter, r *http.Request) {
		name := s.Cfg.Name
		if name == "" {
			name = "single sign-on"
		}
		out := map[string]string{"name": name}
		if s.Cfg.ClientSecret != "" {
			out["login"] = "/api/auth/oidc/login"
		}
		if s.Cfg.EdgeAudience != "" {
			out["edge"] = "/api/auth/oidc/edge"
		}
		writeJSON(w, 200, map[string]any{"oidc": out})
	})
	mux.HandleFunc("GET /api/auth/oidc/login", s.login)
	mux.HandleFunc("GET /api/auth/oidc/callback", s.callback)
	mux.HandleFunc("GET /api/auth/oidc/edge", s.edge)
}

func (s *SSO) login(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.ClientSecret == "" { // proxy-only setup: there is no browser flow to start
		ssoFail(w, r, "sign in through the proxy")
		return
	}
	p, err := s.discover(r.Context())
	if err != nil {
		s.Auth.Log.Error("oidc discovery", "err", err)
		ssoFail(w, r, "the sign-in provider could not be reached")
		return
	}
	state, nonce, verifier := rnd(), rnd(), oauth2.GenerateVerifier()
	now := time.Now()
	s.mu.Lock()
	if s.pending == nil {
		s.pending = map[string]ssoPending{}
	}
	for k, v := range s.pending {
		if now.After(v.expires) {
			delete(s.pending, k)
		}
	}
	if len(s.pending) > 2000 {
		s.mu.Unlock()
		ssoFail(w, r, "too many sign-ins in progress; try again shortly")
		return
	}
	s.pending[state] = ssoPending{nonce: nonce, verifier: verifier, expires: now.Add(10 * time.Minute)}
	s.mu.Unlock()
	// Lax: the provider sends the browser back with a cross-site navigation.
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Value: state, Path: "/api/auth/oidc", MaxAge: 600, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r)})
	http.Redirect(w, r, s.oauth(p).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), http.StatusFound)
}

func (s *SSO) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	state := q.Get("state")
	ck, err := r.Cookie(ssoCookie)
	http.SetCookie(w, &http.Cookie{Name: ssoCookie, Path: "/api/auth/oidc", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: isHTTPS(r)})
	s.mu.Lock()
	st, known := s.pending[state]
	delete(s.pending, state) // a state works once
	s.mu.Unlock()
	if err != nil || !known || time.Now().After(st.expires) || subtle.ConstantTimeCompare([]byte(ck.Value), []byte(state)) != 1 {
		ssoFail(w, r, "the sign-in expired or did not start here; try again")
		return
	}
	if q.Get("error") != "" {
		ssoFail(w, r, "the provider refused the sign-in")
		return
	}
	p, err := s.discover(r.Context())
	if err != nil {
		ssoFail(w, r, "the sign-in provider could not be reached")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	tok, err := s.oauth(p).Exchange(ctx, q.Get("code"), oauth2.VerifierOption(st.verifier))
	if err != nil {
		s.Auth.Log.Warn("oidc exchange", "err", err)
		ssoFail(w, r, "the provider rejected the sign-in")
		return
	}
	raw, _ := tok.Extra("id_token").(string)
	idt, err := p.Verifier(&oidc.Config{ClientID: s.Cfg.ClientID}).Verify(ctx, raw)
	if err != nil {
		s.Auth.Log.Warn("oidc verify", "err", err)
		ssoFail(w, r, "the provider's identity token was not valid")
		return
	}
	var c struct {
		Email         string `json:"email"`
		EmailVerified *bool  `json:"email_verified"`
		Nonce         string `json:"nonce"`
	}
	if idt.Claims(&c) != nil || subtle.ConstantTimeCompare([]byte(c.Nonce), []byte(st.nonce)) != 1 {
		ssoFail(w, r, "the provider's identity token was not valid")
		return
	}
	s.complete(w, r, idt.Issuer, idt.Subject, c.Email, c.EmailVerified != nil && *c.EmailVerified, "oidc")
}

// edge signs in with the ID token the trusted front door (Caddy + oauth2-proxy) forwards as "Authorization: Bearer". The
// token is verified like a callback token, but against the proxy's client id and with no nonce; the email list decides
// who gets in, so the front door never does.
func (s *SSO) edge(w http.ResponseWriter, r *http.Request) {
	if s.Cfg.EdgeAudience == "" {
		http.NotFound(w, r)
		return
	}
	ip := net.ParseIP(clientIP(r)) // the TCP peer: never a forwarded header
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" || len(raw) > 8192 || !ipIn(ip, s.Cfg.EdgeProxies) {
		s.Auth.audit(r, "login_failed", "", "", "Edge SSO: no token, or not from a trusted proxy")
		ssoFail(w, r, "this sign-in only works through the sign-in proxy")
		return
	}
	if s.Auth.locked("ip:" + clientIP(r)) {
		ssoFail(w, r, "too many failed attempts; try again in a few minutes")
		return
	}
	p, err := s.discover(r.Context())
	if err != nil {
		ssoFail(w, r, "the sign-in provider could not be reached")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	idt, err := p.Verifier(&oidc.Config{ClientID: s.Cfg.EdgeAudience}).Verify(ctx, raw)
	if err != nil {
		s.Auth.Log.Warn("edge sso verify", "err", err)
		s.Auth.fail("ip:" + clientIP(r))
		s.Auth.audit(r, "login_failed", "", "", "Edge SSO: token refused")
		ssoFail(w, r, "the identity token from the sign-in proxy was not valid")
		return
	}
	var c struct {
		Email         string `json:"email"`
		EmailVerified *bool  `json:"email_verified"`
	}
	if idt.Claims(&c) != nil {
		ssoFail(w, r, "the identity token from the sign-in proxy was not valid")
		return
	}
	s.complete(w, r, idt.Issuer, idt.Subject, c.Email, c.EmailVerified != nil && *c.EmailVerified, "edge")
}

func ipIn(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if ip != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// complete finishes any sign-in once the token is verified: a verified, listed email gets a role, an account and a session.
func (s *SSO) complete(w http.ResponseWriter, r *http.Request, issuer, subject, email string, verified bool, how string) {
	email = strings.ToLower(strings.TrimSpace(email))
	role, listed := s.Cfg.EmailRoles[email]
	switch {
	case !verified || email == "":
		s.Auth.audit(r, "login_refused", email, "", how+": email missing or not verified")
		ssoFail(w, r, "your email address is not verified with the provider")
		return
	case !listed:
		s.Auth.audit(r, "login_refused", email, "", how+": not on the allow-list")
		ssoFail(w, r, "your account has no access here; ask an admin")
		return
	}
	u, err := s.Auth.Accounts.EnsureSSO(issuer+"|"+subject, email, role)
	if err != nil {
		s.Auth.Log.Error("sso account", "err", err)
		ssoFail(w, r, "could not set up your account")
		return
	}
	s.Auth.start(w, r, u.Name)
	s.Auth.Log.Info("login", "user", u.Name, "how", how, "ip", clientIP(r))
	s.Auth.audit(r, "login", u.Name, "", how)
	http.Redirect(w, r, "/", http.StatusFound)
}
