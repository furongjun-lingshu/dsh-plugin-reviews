package core

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

type M = map[string]any
type Access uint8

const (
	Public Access = iota
	User
	Admin
)

type App struct {
	DB          *sql.DB
	MediaDir    string
	Secure      bool
	NoPageCache bool
	Mux         http.ServeMux
	Routes      map[string]Access
	CacheEpoch  atomic.Uint64
}

// InvalidateCache bumps the page-cache epoch so cached anonymous HTML pages
// rebuild cleanly on the next request.
func (a *App) InvalidateCache() { a.CacheEpoch.Add(1) }
type Request struct {
	R                               *http.Request
	W                               http.ResponseWriter
	App                             *App
	DB                              *sql.DB
	UserID, Role, Status, RequestID string
	Nickname, AvatarURL             string
	SessionID                       string
	charges                         map[string]int64
}

func (r *Request) Param(name string) string { return r.R.PathValue(name) }
func (r *Request) Query(name string) string { return r.R.URL.Query().Get(name) }
func (r *Request) Bind(dst any) error {
	d := json.NewDecoder(http.MaxBytesReader(r.W, r.R.Body, 2<<20))
	if e := d.Decode(dst); e != nil || d.Decode(new(any)) != io.EOF {
		return Invalid("请求体不是合法 JSON。")
	}
	return nil
}

type Result struct {
	Status int
	Data   any
}

func (r *Request) JSON(status int, data any) (any, error) { return Result{status, data}, nil }

// Written is returned by handlers which already sent a redirect or streamed a file.
var Written = &struct{ sent bool }{true}

type Error struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Fields  any    `json:"fields,omitempty"`
	Context M      `json:"context,omitempty"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }
func Fail(status int, code, message string) error {
	return &Error{Status: status, Code: code, Message: message}
}
func Invalid(message string) error  { return Fail(400, "input_invalid", message) }
func Missing() error                { return Fail(404, "target_unavailable", "目标不可用。") }
func Conflict(message string) error { return Fail(409, "version_conflict", message) }
func Forbidden() error              { return Fail(403, "forbidden", "没有权限执行此操作。") }
func ID() string                    { return uuid.Must(uuid.NewV7()).String() }
func Digest(s string) string        { v := sha256.Sum256([]byte(s)); return hex.EncodeToString(v[:]) }

var markdown = goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.Linkify))

func Markdown(s string) string {
	var b bytes.Buffer
	if e := markdown.Convert([]byte(s), &b); e != nil {
		return ""
	}
	return b.String()
}
func (a *App) CookieName() string {
	if a.Secure {
		return "__Host-dsh_session"
	}
	return "dsh_session_dev"
}
func (r *Request) resolve() error {
	cookie, err := r.R.Cookie(r.App.CookieName())
	if errors.Is(err, http.ErrNoCookie) || cookie != nil && cookie.Value == "" {
		return nil
	}
	if err != nil {
		return err
	}
	now := Now()
	err = r.DB.QueryRowContext(r.R.Context(), `SELECT s.id,u.id,u.role,u.account_status,coalesce(u.nickname,''),coalesce(u.avatar_url,'') FROM user_sessions s JOIN users u ON u.id=s.user_id WHERE s.token_digest=? AND s.revoked_at IS NULL AND s.expires_at>? AND s.absolute_expires_at>? AND u.account_status='active'`, Digest(cookie.Value), now, now).Scan(&r.SessionID, &r.UserID, &r.Role, &r.Status, &r.Nickname, &r.AvatarURL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}
func (a *App) Enabled(key string, fallback bool) (bool, error) {
	var value string
	err := a.DB.QueryRow(`SELECT value FROM site_settings WHERE key=?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return fallback, nil
	}
	return value == "true", err
}
func (r *Request) Guard(access Access) error {
	path := r.R.URL.Path
	if strings.HasPrefix(path, "/api/forum/") || strings.HasPrefix(path, "/api/admin/forum/") || path == "/api/me/forum-posts" || path == "/admin/forum" || path == "/forum" || strings.HasPrefix(path, "/forum/") {
		open, err := r.App.Enabled("forum.enabled", true)
		if err != nil {
			return err
		}
		if !open {
			return Missing()
		}
	}
	if path == "/api/me/roles" || strings.HasPrefix(path, "/api/me/roles/") {
		open, err := r.App.Enabled("roles.enabled", true)
		if err != nil {
			return err
		}
		if !open {
			return Missing()
		}
	}
	if err := r.resolve(); err != nil {
		return err
	}
	if access != Public && r.UserID == "" {
		return Fail(401, "unauthenticated", "请先登录。")
	}
	if access == Admin && r.Role != "admin" {
		return Forbidden()
	}
	return nil
}

var validID = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,128}$`)

func (a *App) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "private, no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	id := r.Header.Get("X-Request-Id")
	if !validID.MatchString(id) {
		id = ID()
	}
	h.Set("X-Request-Id", id)
	a.Mux.ServeHTTP(w, r)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		a.InvalidateCache()
	}
}

var protection = http.NewCrossOriginProtection()

func (a *App) Handle(pattern string, access Access, h func(*Request) (any, error)) {
	if a.Routes == nil {
		a.Routes = map[string]Access{}
	}
	a.Routes[pattern] = access
	a.Mux.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
		r := &Request{R: req, W: w, App: a, DB: a.DB, RequestID: w.Header().Get("X-Request-Id")}
		var data any
		var err error
		if err = r.Guard(access); err == nil {
			if protection.Check(req) != nil {
				err = Forbidden()
			} else {
				data, err = h(r)
			}
		}
		if data == Written && err == nil {
			return
		}
		status := 200
		body := M{"ok": err == nil, "request_id": r.RequestID}
		if err != nil {
			var domain *Error
			if !errors.As(err, &domain) {
				slog.Error("handler failed", "pattern", pattern, "request_id", r.RequestID, "kind", errorKind(err))
				domain = &Error{Status: 500, Code: "internal", Message: "服务器处理失败，请稍后重试。"}
			}
			status = domain.Status
			body["error"] = domain
			w.Header().Set("Cache-Control", "private, no-store")
		} else {
			if result, ok := data.(Result); ok {
				status, data = result.Status, result.Data
			}
			body["data"] = data
		}
		encoded, e := json.Marshal(body)
		if e != nil {
			http.Error(w, "internal", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write(encoded)
	})
}
func errorKind(err error) string {
	if errors.Is(err, sql.ErrNoRows) {
		return "no rows"
	}
	return "unexpected"
}

// TestApp creates a real empty migrated database without reading production configuration.
func TestApp(t interface {
	Helper()
	TempDir() string
	Fatal(...any)
	Cleanup(func())
}) *App {
	t.Helper()
	dir := t.TempDir()
	db, e := Open(filepath.Join(dir, "app.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	if e = Migrate(db); e != nil {
		t.Fatal(e)
	}
	return &App{DB: db, MediaDir: dir, NoPageCache: true}
}
