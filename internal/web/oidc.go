package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Sign-in through an OpenID Connect provider (the oidc: block), for a
// network with one login across its sites. Authorization code flow with
// PKCE and the client secret; the person is read from the provider's
// userinfo endpoint over TLS with the token it just returned, so there is
// no ID token signature to check here. The provider must vouch for a
// Discord account (the discord_id claim): HopReact still keys users by it.

const oidcVerifierCookie = "hopreact_oidc_pkce"

var discordIDPattern = regexp.MustCompile(`^[0-9]{17,20}$`)

type oidcEndpoints struct {
	Issuer   string `json:"issuer"`
	Auth     string `json:"authorization_endpoint"`
	Token    string `json:"token_endpoint"`
	UserInfo string `json:"userinfo_endpoint"`
}

type oidcClient struct {
	issuer, clientID, clientSecret, redirectURI string
	http                                        *http.Client

	mu   sync.Mutex
	ep   *oidcEndpoints
	epAt time.Time
}

// oidcPerson is what HopReact reads from the provider.
type oidcPerson struct {
	Sub             string `json:"sub"`
	Name            string `json:"name"`
	DiscordID       string `json:"discord_id"`
	DiscordUsername string `json:"discord_username"`
	DiscordAvatar   string `json:"discord_avatar"`
}

func (o *oidcClient) endpoints(ctx context.Context) (*oidcEndpoints, error) {
	o.mu.Lock()
	if o.ep != nil && time.Since(o.epAt) < time.Hour {
		ep := o.ep
		o.mu.Unlock()
		return ep, nil
	}
	o.mu.Unlock()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, o.issuer+"/.well-known/openid-configuration", nil)
	var ep oidcEndpoints
	if err := o.getJSON(req, &ep); err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	if strings.TrimRight(ep.Issuer, "/") != o.issuer {
		return nil, errors.New("oidc discovery: issuer does not match")
	}
	iss, _ := url.Parse(o.issuer)
	for _, raw := range []string{ep.Auth, ep.Token, ep.UserInfo} {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host != iss.Host {
			return nil, errors.New("oidc discovery: endpoints must be https on the issuer's host")
		}
	}
	o.mu.Lock()
	o.ep, o.epAt = &ep, time.Now()
	o.mu.Unlock()
	return &ep, nil
}

func (o *oidcClient) getJSON(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := o.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(out)
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorizeURL is where sign-in sends the browser.
func (o *oidcClient) authorizeURL(ctx context.Context, state, verifier string) (string, error) {
	ep, err := o.endpoints(ctx)
	if err != nil {
		return "", err
	}
	q := url.Values{"client_id": {o.clientID}, "redirect_uri": {o.redirectURI}, "response_type": {"code"},
		"scope": {"openid profile discord"}, "state": {state}, "code_challenge": {pkceChallenge(verifier)}, "code_challenge_method": {"S256"}}
	return ep.Auth + "?" + q.Encode(), nil
}

// exchange trades the code and reads the person behind it.
func (o *oidcClient) exchange(ctx context.Context, code, verifier string) (oidcPerson, error) {
	ep, err := o.endpoints(ctx)
	if err != nil {
		return oidcPerson{}, err
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {o.redirectURI}, "code_verifier": {verifier}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ep.Token, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(o.clientID), url.QueryEscape(o.clientSecret))
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := o.getJSON(req, &tok); err != nil || tok.AccessToken == "" {
		return oidcPerson{}, fmt.Errorf("oidc token: %v", err)
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, ep.UserInfo, nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	var p oidcPerson
	if err := o.getJSON(req, &p); err != nil || p.Sub == "" {
		return oidcPerson{}, fmt.Errorf("oidc userinfo: %v", err)
	}
	return p, nil
}

func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	state, err1 := randomToken()
	verifier, err2 := randomToken()
	if err1 != nil || err2 != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	to, err := s.oidc.authorizeURL(r.Context(), state, verifier)
	if err != nil {
		s.Log.Error("oidc start", "err", err)
		http.Error(w, "Sign-in is unavailable right now. Try again in a minute.", http.StatusBadGateway)
		return
	}
	for _, c := range []*http.Cookie{{Name: oauthStateCookie, Value: state}, {Name: oidcVerifierCookie, Value: verifier}} {
		c.Path, c.HttpOnly, c.Secure, c.SameSite, c.MaxAge = "/auth/", true, s.secure, http.SameSiteLaxMode, 600
		http.SetCookie(w, c)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.NotFound(w, r)
		return
	}
	stateCookie, err := r.Cookie(oauthStateCookie)
	verifier, verr := r.Cookie(oidcVerifierCookie)
	for _, n := range []string{oauthStateCookie, oidcVerifierCookie} {
		http.SetCookie(w, &http.Cookie{Name: n, Path: "/auth/", MaxAge: -1, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
	}
	if r.URL.Query().Get("error") != "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	if err != nil || verr != nil || stateCookie.Value == "" || verifier.Value == "" ||
		subtle.ConstantTimeCompare([]byte(stateCookie.Value), []byte(r.URL.Query().Get("state"))) != 1 {
		http.Error(w, "sign-in state mismatch — please try again", http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	p, err := s.oidc.exchange(r.Context(), code, verifier.Value)
	if err != nil {
		s.Log.Error("oidc exchange failed", "err", err)
		http.Error(w, "Sign-in failed. Try again.", http.StatusBadGateway)
		return
	}
	if !discordIDPattern.MatchString(p.DiscordID) {
		http.Error(w, "Your account has no Discord linked, and alerts are sent as Discord messages. Link Discord on your account page, then sign in again.", http.StatusForbidden)
		return
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = p.DiscordUsername
	}
	avatar := p.DiscordAvatar
	if !regexp.MustCompile(`^(a_)?[0-9a-f]{32}$`).MatchString(avatar) {
		avatar = ""
	}
	s.finishSignIn(w, r, p.DiscordID, name, avatar, true)
}
