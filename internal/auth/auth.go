// Package auth implements the public session and GitHub sign-in endpoints.
package auth

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"review/internal/core"
)

const (
	day      = 24 * time.Hour
	validity = 7 * day
	absolute = 30 * day
)

func Register(a *core.App) {
	register(a, http.DefaultTransport)
}

func register(a *core.App, transport http.RoundTripper) {
	login := githubLogin{client: &http.Client{
		Transport: transport, Timeout: 30 * time.Second,
		// Never forward the client secret or access token to another URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	a.Handle("GET /api/session", core.Public, session)
	a.Handle("DELETE /api/session", core.Public, logout)
	a.Handle("GET /api/auth/github/start", core.Public, start)
	a.Handle("GET /api/auth/github/callback", core.Public, login.callback)
	a.Handle("POST /api/testing/session", core.Public, testLogin)
}

func token() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func setCookie(r *core.Request, name, value string, lifetime time.Duration) {
	age := int(lifetime / time.Second)
	if lifetime == 0 {
		age = -1 // net/http serializes this as Max-Age=0.
	}
	http.SetCookie(r.W, &http.Cookie{Name: name, Value: value, MaxAge: age,
		Secure: r.App.Secure || strings.HasPrefix(name, "__Host-"), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func session(r *core.Request) (any, error) {
	forum, err := r.App.Enabled("forum.enabled", true)
	if err != nil {
		return nil, err
	}
	_, configured := githubConfig()
	data := core.M{"authenticated": false, "githubLoginConfigured": configured, "forumEnabled": forum, "testLoginEnabled": testAllowed(r.R)}
	if r.SessionID == "" {
		return data, nil
	}
	now := core.Now()
	var nickname, role string
	var seen, renewed int64
	ctx := r.R.Context()
	err = r.DB.QueryRowContext(ctx, `SELECT u.nickname,u.role,s.last_seen_at,s.last_renewed_at
		FROM users u JOIN user_sessions s ON s.user_id=u.id WHERE s.id=? AND u.id=? AND u.account_status='active'
		AND s.revoked_at IS NULL AND s.expires_at>? AND s.absolute_expires_at>?`, r.SessionID, r.UserID, now, now).Scan(&nickname, &role, &seen, &renewed)
	if errors.Is(err, sql.ErrNoRows) {
		return data, nil
	}
	if err != nil {
		return nil, err
	}
	cutoff := now - day.Milliseconds()
	if renewed <= cutoff || seen <= now-(5*time.Minute).Milliseconds() {
		// Recheck the deadlines in the write itself: logout and renewal can race.
		_, err = r.DB.ExecContext(ctx, `UPDATE user_sessions SET last_seen_at=max(last_seen_at,?),
			expires_at=CASE WHEN last_renewed_at<=? THEN min(?,absolute_expires_at) ELSE expires_at END,
			last_renewed_at=CASE WHEN last_renewed_at<=? THEN ? ELSE last_renewed_at END
			WHERE id=? AND revoked_at IS NULL AND expires_at>? AND absolute_expires_at>?
			AND EXISTS (SELECT 1 FROM users WHERE id=user_sessions.user_id AND account_status='active')`,
			now, cutoff, now+validity.Milliseconds(), cutoff, now, r.SessionID, now, now)
		if err != nil {
			return nil, err
		}
	}
	data["authenticated"], data["userId"], data["nickname"] = true, r.UserID, nickname
	data["role"], data["accountStatus"] = role, r.Status
	return data, nil
}

func logout(r *core.Request) (any, error) {
	if r.SessionID != "" {
		if _, err := r.DB.ExecContext(r.R.Context(), `UPDATE user_sessions SET revoked_at=? WHERE id=? AND revoked_at IS NULL`, core.Now(), r.SessionID); err != nil {
			return nil, err
		}
	}
	setCookie(r, r.App.CookieName(), "", 0)
	if r.App.Secure {
		setCookie(r, "dsh_session_dev", "", 0)
	} else {
		setCookie(r, "__Host-dsh_session", "", 0)
	}
	return core.M{"signedOut": true}, nil
}

// Trust the TCP peer, not a forwarded client IP. Reject proxied requests and
// non-local Host/Origin values even when the proxy itself runs on loopback.
func testAllowed(r *http.Request) bool {
	if os.Getenv("REVIEW_ENV") != "development" || os.Getenv("DSH_REVIEW_ALLOW_TEST_LOGIN") != "1" {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return false
	}
	for key := range r.Header {
		k := strings.ToLower(key)
		if k == "forwarded" || strings.HasPrefix(k, "x-forwarded-") || k == "x-real-ip" || k == "cf-connecting-ip" {
			return false
		}
	}
	host = r.Host
	if h, _, e := net.SplitHostPort(host); e == nil {
		host = h
	} else if host == "[::1]" {
		host = "::1"
	}
	if !strings.EqualFold(host, "localhost") && !net.ParseIP(host).IsLoopback() {
		return false
	}
	if origins := r.Header.Values("Origin"); len(origins) != 0 {
		scheme := "http://"
		if r.TLS != nil {
			scheme = "https://"
		}
		if len(origins) != 1 || !strings.EqualFold(origins[0], scheme+r.Host) {
			return false
		}
	}
	return true
}

func testLogin(r *core.Request) (any, error) {
	if !testAllowed(r.R) {
		return nil, core.Missing()
	}
	var input struct {
		ID    string `json:"providerUserId"`
		Login string `json:"providerUsername"`
		Name  string `json:"displayName"`
	}
	if err := r.Bind(&input); err != nil {
		return nil, err
	}
	id, login := strings.TrimSpace(input.ID), strings.TrimSpace(input.Login)
	if id == "" || login == "" {
		return nil, &core.Error{Status: 400, Code: "input_invalid", Message: "缺少 GitHub 身份标识。", Fields: []core.M{
			{"path": "providerUserId", "message": "必填"}, {"path": "providerUsername", "message": "必填"},
		}}
	}
	userID, created, err := signIn(r, identity{id: id, login: login, name: input.Name, profile: "https://github.com/" + url.PathEscape(login)})
	if err != nil {
		return nil, err
	}
	return core.M{"userId": userID, "created": created, "note": "仅显式开启 DSH_REVIEW_ALLOW_TEST_LOGIN=1 且非生产环境时可用。"}, nil
}

type identity struct {
	id, login, name, profile string
	avatar                   *string
}

// Identity, bootstrap and session creation share the same immediate transaction.
// The provider's mutable login must never be used to look up the account.
func signIn(r *core.Request, user identity) (string, bool, error) {
	var userID, status string
	var created bool
	plain := token()
	err := core.Transaction(r, func(tx *sql.Tx) error {
		now := core.Now()
		err := tx.QueryRow(`SELECT u.id,u.account_status FROM external_identities e JOIN users u ON u.id=e.user_id
			WHERE e.provider='github' AND e.provider_user_id=?`, user.id).Scan(&userID, &status)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			created, userID = true, core.ID()
			nickname := strings.TrimSpace(user.name)
			if nickname == "" {
				nickname = user.login
			}
			_, err = tx.Exec(`INSERT INTO users(id,nickname,avatar_url,role,account_status,created_at,updated_at,last_login_at)
				VALUES (?,?,?,'user','active',?,?,?)`, userID, nickname, user.avatar, now, now, now)
		case err != nil:
			return err
		case status != "active":
			return core.Fail(403, "account_disabled", "账户已被禁用。")
		default:
			_, err = tx.Exec(`UPDATE users SET last_login_at=?,updated_at=? WHERE id=?`, now, now, userID)
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO external_identities(id,user_id,provider,provider_user_id,provider_username,profile_url,avatar_url,created_at,synced_at)
			VALUES (?,?,'github',?,?,?,?,?,?) ON CONFLICT(provider,provider_user_id) DO UPDATE SET provider_username=excluded.provider_username,
			profile_url=excluded.profile_url,avatar_url=excluded.avatar_url,synced_at=excluded.synced_at`,
			core.ID(), userID, user.id, user.login, user.profile, user.avatar, now, now)
		if err != nil {
			return err
		}
		if strings.TrimSpace(os.Getenv("BOOTSTRAP_ADMIN_GITHUB_ID")) == user.id {
			_, err = tx.Exec(`UPDATE users SET role='admin',management_version=management_version+1,updated_at=?
				WHERE id=? AND role='user' AND account_status='active' AND NOT EXISTS
				(SELECT 1 FROM users WHERE role='admin' AND account_status='active')`, now, userID)
			if err != nil {
				return err
			}
		}
		_, err = tx.Exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at)
			VALUES (?,?,?,?,?,?,?,?)`, core.ID(), userID, core.Digest(plain), now, now+validity.Milliseconds(), now+absolute.Milliseconds(), now, now)
		return err
	})
	if err == nil {
		setCookie(r, r.App.CookieName(), plain, absolute)
	}
	return userID, created, err
}
