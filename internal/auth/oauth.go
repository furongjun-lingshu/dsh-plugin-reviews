package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"review/internal/core"
)

const (
	bindingCookie = "dsh_oauth_binding"
	challengeTTL  = 10 * time.Minute
	callbackPath  = "/api/auth/github/callback"
)

type config struct {
	id, secret, redirect string
	key                  [32]byte
}

func githubConfig() (config, bool) {
	get := func(key string) string { return strings.TrimSpace(os.Getenv(key)) }
	cfg := config{id: get("GITHUB_CLIENT_ID"), secret: get("GITHUB_CLIENT_SECRET"), redirect: get("GITHUB_REDIRECT_URI")}
	u, err := url.Parse(cfg.redirect)
	if cfg.id == "" || cfg.secret == "" || err != nil || u.Hostname() == "" || u.User != nil || u.Path != callbackPath || u.Fragment != "" || u.RawQuery != "" {
		return config{}, false
	}
	dev := os.Getenv("REVIEW_ENV") == "development"
	local := strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && !(dev && local && u.Scheme == "http") {
		return config{}, false
	}
	secret := get("SESSION_SECRET")
	if len(secret) < 32 {
		if !dev {
			return config{}, false
		}
		secret = cfg.secret
	}
	cfg.key = sha256.Sum256([]byte("dsh-review/oauth/pkce/v1\x00" + secret))
	return cfg, true
}

// Keep the original JSON column, but never put the verifier itself in the DB.
// Authenticate the return path and both browser-supplied values with the ciphertext.
type envelope struct {
	Version    int    `json:"v"`
	Algorithm  string `json:"alg"`
	Ciphertext []byte `json:"ciphertext"`
}

func (cfg config) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(cfg.key[:])
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func aad(state, binding, target string) []byte {
	return []byte(core.Digest(state) + core.Digest(binding) + target)
}

func returnPath(raw string) string {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "/") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil {
		return "/"
	}
	// Browsers treat backslashes as slashes in HTTP URLs. Check both the
	// supplied form and the decoded form that a client may later navigate to.
	check := s
	for i := 0; i < 4; i++ {
		if strings.HasPrefix(check, "//") || strings.ContainsAny(check, "\\") || strings.IndexFunc(check, func(c rune) bool { return c < 32 || c == 127 }) >= 0 {
			return "/"
		}
		decoded, err := url.PathUnescape(check)
		if err != nil || decoded == check {
			return s
		}
		check = decoded
	}
	return "/"
}

func redirect(r *core.Request, location string) (any, error) {
	r.W.Header().Set("Location", location)
	r.W.WriteHeader(http.StatusFound)
	return core.Written, nil
}

func loginError(r *core.Request, status int, message string) (any, error) {
	r.W.Header().Set("Content-Type", "text/html; charset=utf-8")
	r.W.WriteHeader(status)
	fmt.Fprintf(r.W, `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><title>登录未完成</title><main><h1>登录未完成</h1><p>%s</p><p>追踪号：%s</p><a href="/">返回首页</a> · <a href="/api/auth/github/start">重新登录</a></main></html>`, html.EscapeString(message), html.EscapeString(r.RequestID))
	return core.Written, nil
}

func notConfigured(r *core.Request) (any, error) {
	return loginError(r, 503, "GitHub 登录尚未配置。请检查 GITHUB_CLIENT_ID、GITHUB_CLIENT_SECRET、GITHUB_REDIRECT_URI（本站 /api/auth/github/callback）及生产环境 SESSION_SECRET（至少 32 字节）。")
}

func start(r *core.Request) (any, error) {
	r.W.Header().Set("Referrer-Policy", "no-referrer")
	cfg, ok := githubConfig()
	if !ok {
		return notConfigured(r)
	}
	aead, err := cfg.aead()
	if err != nil {
		return nil, err
	}
	state, binding, verifier := token(), token(), token()
	target := returnPath(r.Query("returnTo"))
	sealed := aead.Seal(nil, nil, []byte(verifier), aad(state, binding, target))
	encoded, err := json.Marshal(envelope{1, "A256GCM", sealed})
	if err != nil {
		return nil, err
	}
	now := core.Now()
	_, err = r.DB.ExecContext(r.R.Context(), `INSERT INTO oauth_login_challenges
		(id,provider,state_digest,browser_binding_digest,code_verifier_envelope,return_path,created_at,expires_at)
		VALUES (?,'github',?,?,?,?,?,?)`, core.ID(), core.Digest(state), core.Digest(binding), string(encoded), target, now, now+challengeTTL.Milliseconds())
	if err != nil {
		return nil, err
	}
	setCookie(r, bindingCookie, binding, challengeTTL)
	hash := sha256.Sum256([]byte(verifier))
	params := url.Values{"client_id": {cfg.id}, "redirect_uri": {cfg.redirect}, "scope": {"read:user"}, "state": {state},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}}
	return redirect(r, "https://github.com/login/oauth/authorize?"+params.Encode())
}

func (g githubLogin) callback(r *core.Request) (any, error) {
	r.W.Header().Set("Referrer-Policy", "no-referrer")
	q := r.R.URL.Query()
	if q.Has("error") {
		return loginError(r, 400, "你取消了 GitHub 授权，未建立登录。")
	}
	code, state := q.Get("code"), q.Get("state")
	if len(q["code"]) != 1 || len(q["state"]) != 1 || strings.TrimSpace(code) == "" || strings.TrimSpace(state) == "" {
		return loginError(r, 400, "回调缺少必要参数（code / state）。")
	}
	cookies := r.R.CookiesNamed(bindingCookie)
	if len(cookies) != 1 || cookies[0].Value == "" {
		return loginError(r, 400, "找不到本次登录的浏览器绑定，请从站内重新发起登录。")
	}
	cfg, ok := githubConfig()
	if !ok {
		return notConfigured(r)
	}
	binding := cookies[0].Value
	now := core.Now()
	var encoded, target string
	// Commit consumption before any network I/O. Even a failed token exchange
	// cannot be retried with the same state, and no DB lock spans the exchange.
	err := r.DB.QueryRowContext(r.R.Context(), `UPDATE oauth_login_challenges SET consumed_at=?
		WHERE provider='github' AND state_digest=? AND browser_binding_digest=? AND consumed_at IS NULL
		AND created_at<=? AND expires_at>? RETURNING code_verifier_envelope,return_path`,
		now, core.Digest(state), core.Digest(binding), now, now).Scan(&encoded, &target)
	if errors.Is(err, sql.ErrNoRows) {
		var used bool
		err = r.DB.QueryRowContext(r.R.Context(), `SELECT EXISTS(SELECT 1 FROM oauth_login_challenges WHERE provider='github'
			AND state_digest=? AND browser_binding_digest=? AND consumed_at IS NOT NULL AND expires_at>?)`, core.Digest(state), core.Digest(binding), now).Scan(&used)
		if err != nil {
			return nil, err
		}
		if used {
			return loginError(r, 409, "该登录请求已被使用，请重新登录。")
		}
		return loginError(r, 404, "登录会话无效或已过期，请重新登录。")
	}
	if err != nil {
		return nil, err
	}
	setCookie(r, bindingCookie, "", 0)
	aead, err := cfg.aead()
	if err != nil {
		return nil, err
	}
	var env envelope
	if json.Unmarshal([]byte(encoded), &env) != nil || env.Version != 1 || env.Algorithm != "A256GCM" {
		return loginError(r, 400, "登录挑战无效，请重新登录。")
	}
	verifier, err := aead.Open(nil, nil, env.Ciphertext, aad(state, binding, target))
	if err != nil {
		return loginError(r, 400, "登录挑战无效，请重新登录。")
	}
	user, err := g.exchange(r.R.Context(), cfg, code, string(verifier))
	if err != nil {
		if errors.Is(err, errDenied) {
			return loginError(r, 404, "GitHub 授权未通过，请重新登录。")
		}
		return loginError(r, 503, "与 GitHub 通信失败，请稍后重试。")
	}
	_, created, err := signIn(r, user)
	if err != nil {
		var domain *core.Error
		if errors.As(err, &domain) {
			return loginError(r, domain.Status, domain.Message)
		}
		return nil, err
	}
	target = returnPath(target)
	if created {
		target = "/onboarding?returnTo=" + url.QueryEscape(target)
	}
	return redirect(r, target)
}
