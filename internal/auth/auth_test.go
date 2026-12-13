package auth

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"review/internal/core"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func setup(t *testing.T, transport roundTrip) *core.App {
	t.Helper()
	t.Setenv("REVIEW_ENV", "development")
	t.Setenv("DSH_REVIEW_ALLOW_TEST_LOGIN", "1")
	t.Setenv("GITHUB_CLIENT_ID", "client")
	t.Setenv("GITHUB_CLIENT_SECRET", "offline-test-client-secret")
	t.Setenv("GITHUB_REDIRECT_URI", "http://127.0.0.1:3100"+callbackPath)
	t.Setenv("BOOTSTRAP_ADMIN_GITHUB_ID", "42")
	t.Setenv("SESSION_SECRET", "")
	a := core.TestApp(t)
	if transport == nil {
		transport = func(*http.Request) (*http.Response, error) {
			t.Error("unexpected provider request")
			return nil, errors.New("offline")
		}
	}
	register(a, transport)
	return a
}

const testBody = `{"providerUserId":"42","providerUsername":"alice","displayName":"Alice","role":"user"}`

func request(a *core.App, method, path string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://127.0.0.1:3100"+path, strings.NewReader(testBody))
	req.RemoteAddr = "127.0.0.1:55555"
	if cookie != nil {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	return w
}

func data(t *testing.T, w *httptest.ResponseRecorder) core.M {
	t.Helper()
	var resp struct {
		OK   bool   `json:"ok"`
		Data core.M `json:"data"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &resp) != nil || !resp.OK {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	return resp.Data
}

func checkCookie(t *testing.T, w *httptest.ResponseRecorder, name string, age int, secure bool) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name != name {
			continue
		}
		if c.MaxAge != age || c.Secure != secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteLaxMode || (c.Value == "") != (age < 0) {
			t.Fatalf("invalid cookie attributes for %s: %v", name, c)
		}
		return c
	}
	t.Fatalf("missing %s cookie (%d): %s", name, w.Code, w.Body.String())
	return nil
}

func TestTestingSessionGate(t *testing.T) {
	a := setup(t, nil)
	for _, tc := range []struct{ env, flag, peer, host, forwarded string }{
		{"production", "1", "127.0.0.1:1", "localhost", ""}, {"", "1", "127.0.0.1:1", "localhost", ""},
		{"development ", "1", "127.0.0.1:1", "localhost", ""}, {"development", "true", "127.0.0.1:1", "localhost", ""},
		{"development", "1", "192.0.2.5:1", "localhost", ""}, {"development", "1", "127.0.0.1:1", "site.example", ""},
		{"development", "1", "127.0.0.1:1", "localhost", "X-Forwarded-For"}, {"development", "1", "[::1]:1", "[::1]:80", "Forwarded"},
		{"development", "1", "bad", "localhost", ""},
	} {
		t.Setenv("REVIEW_ENV", tc.env)
		t.Setenv("DSH_REVIEW_ALLOW_TEST_LOGIN", tc.flag)
		req := httptest.NewRequest("POST", "/api/testing/session", strings.NewReader(testBody))
		req.RemoteAddr, req.Host = tc.peer, tc.host
		if tc.forwarded != "" {
			req.Header.Set(tc.forwarded, "127.0.0.1")
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		if w.Code != 404 || len(w.Result().Cookies()) != 0 {
			t.Fatalf("test login not hidden: %+v => %d", tc, w.Code)
		}
	}
	if w := request(a, "POST", "/api/session", nil); w.Code != 405 {
		t.Fatal(w.Code)
	}
	req := httptest.NewRequest("POST", "http://localhost/api/testing/session", strings.NewReader(testBody))
	req.RemoteAddr = "[::1]:42"
	req.Header.Set("Origin", "https://other.example")
	w := httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if w.Code != 403 && w.Code != 404 {
		t.Fatal(w.Code)
	}
	req.Header.Set("Origin", "http://localhost")
	w = httptest.NewRecorder()
	a.ServeHTTP(w, req)
	if d := data(t, w); d["created"] != true {
		t.Fatal(d)
	}
}

func TestSessionLifetimeAndLogout(t *testing.T) {
	a := setup(t, nil)
	d := data(t, request(a, "GET", "/api/session", nil))
	if d["authenticated"] != false || d["userId"] != nil || d["githubLoginConfigured"] != true || d["testLoginEnabled"] != true || d["forumEnabled"] != true {
		t.Fatal(d)
	}
	w := request(a, "POST", "/api/testing/session", nil)
	first := data(t, w)
	c := checkCookie(t, w, "dsh_session_dev", 2592000, false)
	var digest string
	var ttl, hard int64
	if err := a.DB.QueryRow(`SELECT token_digest,expires_at-created_at,absolute_expires_at-created_at FROM user_sessions`).Scan(&digest, &ttl, &hard); err != nil || digest != core.Digest(c.Value) || ttl != validity.Milliseconds() || hard != absolute.Milliseconds() {
		t.Fatal(err, ttl, hard)
	}
	d = data(t, request(a, "GET", "/api/session", c))
	if d["userId"] != first["userId"] || d["nickname"] != "Alice" || d["role"] != "admin" || d["accountStatus"] != "active" || d["authenticated"] != true {
		t.Fatal(d)
	}
	now := core.Now()
	if _, err := a.DB.Exec(`UPDATE user_sessions SET last_renewed_at=?,expires_at=?,absolute_expires_at=?`, now-day.Milliseconds(), now+30000, now+60000); err != nil {
		t.Fatal(err)
	}
	data(t, request(a, "GET", "/api/session", c))
	if err := a.DB.QueryRow(`SELECT expires_at,last_renewed_at FROM user_sessions`).Scan(&ttl, &hard); err != nil || ttl != now+60000 || hard < now {
		t.Fatal(err, ttl, hard)
	}
	if _, err := a.DB.Exec(`UPDATE users SET role='user',nickname='local name'; INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES ('other','admin','admin','active',0,0)`); err != nil {
		t.Fatal(err)
	}
	again := data(t, request(a, "POST", "/api/testing/session", nil))
	if again["created"] != false || again["userId"] != first["userId"] {
		t.Fatal(again)
	}
	d = data(t, request(a, "GET", "/api/session", c))
	if d["role"] != "user" || d["nickname"] != "local name" {
		t.Fatal(d)
	}
	for range 2 {
		w = request(a, "DELETE", "/api/session", c)
		if data(t, w)["signedOut"] != true {
			t.Fatal(w)
		}
		checkCookie(t, w, "dsh_session_dev", -1, false)
		if data(t, request(a, "GET", "/api/session", c))["authenticated"] != false {
			t.Fatal("revoked session reused")
		}
	}
	if _, err := a.DB.Exec(`UPDATE users SET account_status='disabled' WHERE id=?`, first["userId"]); err != nil {
		t.Fatal(err)
	}
	if w = request(a, "POST", "/api/testing/session", nil); w.Code != 403 || !strings.Contains(w.Body.String(), "account_disabled") || len(w.Result().Cookies()) != 0 {
		t.Fatal(w)
	}
}

func reply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func challenge(t *testing.T, a *core.App, target string) (url.Values, *http.Cookie) {
	t.Helper()
	w := request(a, "GET", "/api/auth/github/start?returnTo="+url.QueryEscape(target), nil)
	loc, err := w.Result().Location()
	if err != nil || w.Code != 302 || loc.Scheme != "https" || loc.Host != "github.com" || loc.Path != "/login/oauth/authorize" {
		t.Fatal(err, w.Code, w.Body.String())
	}
	q := loc.Query()
	if q.Get("scope") != "read:user" || q.Get("client_id") != "client" || q.Get("code_challenge_method") != "S256" || len(q.Get("state")) != 43 || q.Has("client_secret") {
		t.Fatal(q)
	}
	return q, checkCookie(t, w, bindingCookie, 600, a.Secure)
}

func TestOAuthBoundOneTimePKCE(t *testing.T) {
	var calls atomic.Int32
	var verifier string
	a := setup(t, func(req *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch req.URL.String() {
		case "https://github.com/login/oauth/access_token":
			var input map[string]string
			if req.Method != "POST" || req.Header.Get("Accept") != "application/json" || json.NewDecoder(req.Body).Decode(&input) != nil || input["client_id"] != "client" || input["client_secret"] != "offline-test-client-secret" || input["code"] != "ok" || input["redirect_uri"] != "https://review.example"+callbackPath {
				t.Error("bad token exchange")
			}
			verifier = input["code_verifier"]
			return reply(200, `{"access_token":"fake"}`), nil
		case "https://api.github.com/user":
			if req.Method != "GET" || req.Header.Get("Authorization") != "Bearer fake" {
				t.Error("bad profile request")
			}
			return reply(200, `{"id":42,"login":"alice","name":"Alice","avatar_url":"https://avatars.example/42"}`), nil
		default:
			t.Error("unexpected URL")
			return nil, errors.New("unexpected URL")
		}
	})
	a.Secure = true
	t.Setenv("REVIEW_ENV", "production")
	t.Setenv("GITHUB_REDIRECT_URI", "https://review.example"+callbackPath)
	if w := request(a, "GET", "/api/auth/github/start", nil); w.Code != 503 || len(w.Result().Cookies()) != 0 {
		t.Fatal(w)
	}
	t.Setenv("SESSION_SECRET", strings.Repeat("x", 32))
	const target = "/plugins?q=abc&sort=new#top"
	q, c := challenge(t, a, target)
	path := callbackPath + "?code=ok&state=" + q.Get("state")
	var stateHash, bindingHash, encoded string
	var ttl int64
	if err := a.DB.QueryRow(`SELECT state_digest,browser_binding_digest,code_verifier_envelope,expires_at-created_at FROM oauth_login_challenges`).Scan(&stateHash, &bindingHash, &encoded, &ttl); err != nil || stateHash != core.Digest(q.Get("state")) || bindingHash != core.Digest(c.Value) || ttl != 600000 {
		t.Fatal(err, ttl)
	}
	if w := request(a, "GET", path, nil); w.Code != 400 {
		t.Fatal(w.Code)
	}
	if w := request(a, "GET", path, &http.Cookie{Name: bindingCookie, Value: "other"}); w.Code != 404 {
		t.Fatal(w.Code)
	}
	if calls.Load() != 0 {
		t.Fatal("exchange before binding")
	}
	out := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { out <- request(a, "GET", path, c) }()
	}
	win, lose := <-out, <-out
	if win.Code != 302 {
		win, lose = lose, win
	}
	if win.Code != 302 || lose.Code != 409 || calls.Load() != 2 {
		t.Fatal(win.Code, lose.Code, calls.Load(), win.Body.String())
	}
	loc, err := win.Result().Location()
	if err != nil || loc.Path != "/onboarding" || loc.Query().Get("returnTo") != target {
		t.Fatal(err, loc)
	}
	checkCookie(t, win, bindingCookie, -1, true)
	s := checkCookie(t, win, "__Host-dsh_session", 2592000, true)
	hash := sha256.Sum256([]byte(verifier))
	if len(verifier) != 43 || strings.Contains(encoded, verifier) || base64.RawURLEncoding.EncodeToString(hash[:]) != q.Get("code_challenge") {
		t.Fatal("PKCE mismatch or plaintext verifier")
	}
	if d := data(t, request(a, "GET", "/api/session", s)); d["role"] != "admin" || d["testLoginEnabled"] != false {
		t.Fatal(d)
	}
	q, c = challenge(t, a, "//outside.example")
	if w := request(a, "GET", callbackPath+"?code=ok&state="+q.Get("state"), c); w.Code != 302 || w.Header().Get("Location") != "/" {
		t.Fatal(w)
	}
}

func TestOAuthFailures(t *testing.T) {
	var calls int
	a := setup(t, func(req *http.Request) (*http.Response, error) {
		calls++
		resp := reply(307, `{"access_token":"should-not-use"}`)
		resp.Header.Set("Location", "https://other.example/")
		return resp, nil
	})
	q, c := challenge(t, a, "/ok")
	path := callbackPath + "?code=ok&state=" + q.Get("state")
	if w := request(a, "GET", path, c); w.Code != 503 || calls != 1 || strings.Contains(w.Body.String(), "should-not-use") {
		t.Fatal(w.Code, calls)
	}
	if w := request(a, "GET", path, c); w.Code != 409 || calls != 1 {
		t.Fatal(w.Code, calls)
	}
	q, c = challenge(t, a, "/ok")
	if _, err := a.DB.Exec(`UPDATE oauth_login_challenges SET created_at=0,expires_at=1 WHERE consumed_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if w := request(a, "GET", callbackPath+"?code=ok&state="+q.Get("state"), c); w.Code != 404 || calls != 1 {
		t.Fatal(w.Code, calls)
	}
	q, c = challenge(t, a, "/ok")
	if _, err := a.DB.Exec(`UPDATE oauth_login_challenges SET return_path='/changed' WHERE consumed_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if w := request(a, "GET", callbackPath+"?code=ok&state="+q.Get("state"), c); w.Code != 400 || calls != 1 {
		t.Fatal(w.Code, calls)
	}
	var count int
	if err := a.DB.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&count); err != nil || count != 0 {
		t.Fatal(err, count)
	}
	t.Setenv("GITHUB_CLIENT_SECRET", "")
	if d := data(t, request(a, "GET", "/api/session", nil)); d["githubLoginConfigured"] != false {
		t.Fatal(d)
	}
	if w := request(a, "GET", "/api/auth/github/start", nil); w.Code != 503 || len(w.Result().Cookies()) != 0 {
		t.Fatal(w.Code)
	}
}

func TestReturnPath(t *testing.T) {
	for _, s := range []string{"", "https://other.example", "//other.example", `/\evil`, "/%5cevil", "/%252Fevil", "/\t/other", "/foo%0D%0ASet-Cookie:x", "javascript:alert(1)"} {
		if got := returnPath(s); got != "/" {
			t.Errorf("%q => %q", s, got)
		}
	}
	for _, s := range []string{"/", "/me?tab=posts#1", "/plugins?a=hello%20world", "/帖/123"} {
		if got := returnPath(s); got != s {
			t.Errorf("%q => %q", s, got)
		}
	}
}
