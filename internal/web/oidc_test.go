package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"hopreact/internal/config"
	"hopreact/internal/discord"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeIssuer is a stand-in OpenID Connect provider over TLS.
func fakeIssuer(t *testing.T, person map[string]any, codes map[string]string) *httptest.Server {
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			json.NewEncoder(w).Encode(map[string]string{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/auth", "token_endpoint": srv.URL + "/token", "userinfo_endpoint": srv.URL + "/me"})
		case "/token":
			id, sec, _ := r.BasicAuth()
			r.ParseForm()
			ch, ok := codes[r.Form.Get("code")]
			delete(codes, r.Form.Get("code"))
			if id != "alerts" || sec != "shh" || !ok || pkceChallenge(r.Form.Get("code_verifier")) != ch {
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"access_token": "at"})
		case "/me":
			json.NewEncoder(w).Encode(person)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func oidcServer(t *testing.T, person map[string]any) (*Server, http.Handler, map[string]string, string) {
	return oidcServerMember(t, person, true)
}

func oidcServerMember(t *testing.T, person map[string]any, inServer bool) (*Server, http.Handler, map[string]string, string) {
	srv, _, _ := newServer(t)
	codes := map[string]string{}
	iss := fakeIssuer(t, person, codes)
	srv.oidc = &oidcClient{issuer: iss.URL, clientID: "alerts", clientSecret: "shh", redirectURI: "http://localhost:8080/auth/oidc/callback", http: iss.Client()}
	// The bot's membership check answers "in the server".
	srv.Discord = discord.New("c", "s", "b", "g", "", &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if !inServer {
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(`{"message":"Unknown Member","code":10007}`)), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"user":{"id":"x"}}`)), Header: http.Header{}}, nil
	})})
	return srv, srv.Routes(), codes, iss.URL
}

func oidcRoundTrip(t *testing.T, h http.Handler, codes map[string]string, iss string, mangle bool) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/oidc/login", nil))
	loc, _ := url.Parse(w.Header().Get("Location"))
	if w.Code != http.StatusSeeOther || !strings.HasPrefix(loc.String(), iss+"/auth?") || loc.Query().Get("code_challenge_method") != "S256" || !strings.Contains(loc.Query().Get("scope"), "discord") {
		t.Fatalf("login went to %q", loc)
	}
	codes["good"] = loc.Query().Get("code_challenge")
	req := httptest.NewRequest("GET", "/auth/oidc/callback?code=good&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	for _, c := range w.Result().Cookies() {
		if mangle && c.Name == oauthStateCookie {
			c.Value = "someone-elses"
		}
		req.AddCookie(c)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestOIDCSignInKeysByDiscordID(t *testing.T) {
	srv, h, codes, iss := oidcServer(t, map[string]any{"sub": "SM-AAAAAAAAAA", "name": "Alex", "discord_id": "123456789012345678", "discord_avatar": "0123456789abcdef0123456789abcdef"})
	w := oidcRoundTrip(t, h, codes, iss, false)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/watches" {
		t.Fatalf("callback = %d %s", w.Code, w.Body)
	}
	u, err := srv.Store.UserByDiscordID(t.Context(), "123456789012345678")
	if err != nil || u.Username != "Alex" {
		t.Fatalf("user %+v %v", u, err)
	}
}

func TestOIDCSignInNeedsDiscordAndMatchingState(t *testing.T) {
	_, h, codes, iss := oidcServer(t, map[string]any{"sub": "SM-BBBBBBBBBB", "name": "No Discord"})
	if w := oidcRoundTrip(t, h, codes, iss, false); w.Code != http.StatusForbidden {
		t.Fatalf("no discord_id = %d", w.Code)
	}
	_, h, codes, iss = oidcServer(t, map[string]any{"sub": "SM-CCCCCCCCCC", "discord_id": "123456789012345678"})
	if w := oidcRoundTrip(t, h, codes, iss, true); w.Code != http.StatusBadRequest {
		t.Fatalf("foreign state = %d", w.Code)
	}
}

func TestDiscordSignInStillWorksBesideOIDC(t *testing.T) {
	_, h, _, _ := oidcServer(t, map[string]any{})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/login", nil))
	if loc := w.Header().Get("Location"); w.Code != http.StatusSeeOther || !strings.HasPrefix(loc, "https://discord.com/oauth2/authorize?") {
		t.Fatalf("/auth/login = %d %s, want Discord", w.Code, loc)
	}
}

func TestOIDCRoutesAreOffWithoutConfig(t *testing.T) {
	_, _, h := newServer(t)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/oidc/login", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("/auth/oidc/login without oidc = %d", w.Code)
	}
}

const rejoin = "https://login.example/auth/discord?link=1&alerts=1"

func TestOIDCOnlyHidesDiscordAndSendsOutsidersToRejoin(t *testing.T) {
	srv, _, codes, iss := oidcServerMember(t, map[string]any{"sub": "SM-GGGGGGGGGG", "name": "New", "discord_id": "223456789012345678"}, false)
	srv.Cfg.OIDC = config.OIDCConfig{Issuer: iss, ClientID: "alerts", ClientSecret: "shh", Name: "ScotMesh", Only: true, RejoinURL: rejoin}
	h := srv.Routes()

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	if body := w.Body.String(); strings.Contains(body, "Sign in with Discord") || !strings.Contains(body, "Sign in with ScotMesh") {
		t.Fatal("the landing page should offer only ScotMesh sign-in")
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/login", nil))
	if !strings.HasPrefix(w.Header().Get("Location"), iss+"/auth?") {
		t.Fatalf("/auth/login went to %q, want the provider", w.Header().Get("Location"))
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/auth/callback?code=x&state=y", nil))
	if w.Header().Get("Location") != "/" {
		t.Fatalf("the Discord callback should be off, got %d %q", w.Code, w.Header().Get("Location"))
	}
	// Not in the server: signed in, then sent to link Discord with the join permission.
	w = oidcRoundTrip(t, h, codes, iss, false)
	if w.Header().Get("Location") != rejoin {
		t.Fatalf("outsider went to %q, want the rejoin page", w.Header().Get("Location"))
	}
	signedIn := false
	for _, c := range w.Result().Cookies() {
		if c.Name == srv.sessionCookieName() && c.Value != "" {
			signedIn = true
		}
	}
	if !signedIn {
		t.Fatal("the outsider should still be signed in")
	}
}

func TestOIDCOnlyNeedsRejoinURL(t *testing.T) {
	c := config.Default()
	c.Site.BaseURL = "https://alerts.example"
	c.OIDC = config.OIDCConfig{Issuer: "https://login.example", ClientID: "a", ClientSecret: "b", Only: true}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "rejoin_url") {
		t.Fatalf("Validate = %v, want a rejoin_url error", err)
	}
}
