// Package site renders complete HTML at the origin. Assets live in a versioned
// directory so relative imports in ES modules always resolve to the same build.
package site

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"review/internal/core"
)

//go:embed templates/*.html assets/*
var files embed.FS
var registrars []func(*Site)

func registerPages(fn func(*Site)) { registrars = append(registrars, fn) }

type Site struct {
	App       *core.App
	Templates *template.Template
	Pages     map[string]core.Access
	Prefix    string
	assets    map[string]bool
	cache     *pageCache
	avatars   *avatarCache
}

func date(v any) string {
	if f, ok := v.(float64); ok {
		v = int64(f)
	}
	ms, e := strconv.ParseInt(fmt.Sprint(v), 10, 64)
	if e != nil || ms <= 0 {
		return "时间未知"
	}
	return time.UnixMilli(ms).In(time.FixedZone("UTC+8", 8*3600)).Format("2006/01/02 15:04")
}
func dict(pairs ...any) (core.M, error) {
	if len(pairs)%2 != 0 {
		return nil, errors.New("odd template arguments")
	}
	m := core.M{}
	for i := 0; i < len(pairs); i += 2 {
		m[fmt.Sprint(pairs[i])] = pairs[i+1]
	}
	return m, nil
}
func New(a *core.App) (*Site, error) {
	funcs := template.FuncMap{"date": date, "md": func(v string) template.HTML { return template.HTML(core.Markdown(v)) }, "dict": dict, "avatarURL": avatarURL, "json": func(v any) (string, error) { b, e := json.Marshal(v); return string(b), e }}
	tmpl, err := template.New("site").Funcs(funcs).ParseFS(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s := &Site{App: a, Templates: tmpl, Pages: map[string]core.Access{}, assets: map[string]bool{}, cache: newPageCache(), avatars: newAvatarCache(a.MediaDir)}
	paths, err := fs.Glob(files, "assets/*")
	if err != nil {
		return nil, err
	}
	sum := sha256.New()
	for _, p := range paths {
		b, e := files.ReadFile(p)
		if e != nil {
			return nil, e
		}
		fmt.Fprintf(sum, "%s:%x;", p, sha256.Sum256(b))
		s.assets[path.Base(p)] = true
	}
	s.Prefix = fmt.Sprintf("/assets/%x/", sum.Sum(nil)[:12])
	for _, p := range paths {
		b, _ := files.ReadFile(p)
		s.asset(path.Base(p), b)
	}
	s.registerAvatarProxy()
	for _, fn := range registrars {
		fn(s)
	}
	return s, nil
}
func Register(a *core.App) *Site {
	s, err := New(a)
	if err != nil {
		panic(err)
	}
	return s
}
func (s *Site) asset(name string, b []byte) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	compressed := buf.Bytes()
	typ := mime.TypeByExtension(path.Ext(name))
	if strings.HasSuffix(name, ".js") {
		typ = "text/javascript; charset=utf-8"
	}
	if strings.HasSuffix(name, ".css") {
		typ = "text/css; charset=utf-8"
	}
	if name == "speculation.json" {
		typ = "application/speculationrules+json"
	}
	s.App.Mux.HandleFunc("GET "+s.Prefix+name, func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
		h.Set("Content-Type", typ)
		h.Set("Vary", "Accept-Encoding")
		h.Del("X-Request-Id")
		data := b
		tag := s.Prefix + name
		for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
			if strings.TrimSpace(part) == "gzip" && len(compressed) < len(b) {
				data = compressed
				tag += ".gz"
				h.Set("Content-Encoding", "gzip")
				break
			}
		}
		h.Set("ETag", strconv.Quote(tag))
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	})
}

// Dispatch a read to the same app in process. No network, no client-controlled host,
// and only the requesting browser's cookie and request ID cross the boundary.
func api(r *core.Request, target string) (core.M, error) {
	u, err := url.ParseRequestURI(target)
	if err != nil || !strings.HasPrefix(u.Path, "/api/") || path.Clean(u.Path) != u.Path || u.IsAbs() {
		return nil, core.Invalid("无效的读取路径。")
	}
	q := r.R.Clone(r.R.Context())
	q.URL = u
	q.RequestURI = target
	q.Method = http.MethodGet
	q.Body = http.NoBody
	q.ContentLength = 0
	q.Header = http.Header{}
	q.Header.Set("Cookie", r.R.Header.Get("Cookie"))
	q.Header.Set("X-Request-Id", r.RequestID)
	rec := httptest.NewRecorder()
	r.App.ServeHTTP(rec, q)
	var envelope struct {
		OK    bool        `json:"ok"`
		Data  core.M      `json:"data"`
		Error *core.Error `json:"error"`
	}
	if err = json.NewDecoder(rec.Body).Decode(&envelope); err != nil {
		return nil, err
	}
	if envelope.Error != nil {
		envelope.Error.Status = rec.Code
		return nil, envelope.Error
	}
	if !envelope.OK {
		return nil, core.Missing()
	}
	return envelope.Data, nil
}
func (s *Site) Page(pattern string, access core.Access, title, name string, load func(*core.Request) (any, error)) {
	s.Pages[pattern] = access
	route := pattern
	if pattern == "/" {
		route = "/{$}"
	}
	s.App.Mux.HandleFunc("GET "+route, func(w http.ResponseWriter, req *http.Request) {
		cacheable := !s.App.NoPageCache && access == core.Public && isPublicCacheablePage(pattern) && req.URL.RawQuery == "" && req.Header.Get("Cookie") == "" && req.Header.Get("Authorization") == ""
		epoch := s.App.CacheEpoch.Load()
		if cacheable {
			if hit, ok := s.cache.get(pattern, epoch); ok {
				h := w.Header()
				h.Set("Content-Type", "text/html; charset=utf-8")
				h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'")
				if s.assets["speculation.json"] {
					h.Set("Speculation-Rules", `"`+s.Prefix+`speculation.json"`)
				}
				h.Set("Cache-Control", "public, max-age=0, s-maxage=60, stale-while-revalidate=600")
				h.Set("Vary", "Cookie, Authorization")
				h.Del("X-Request-Id")
				h.Set("ETag", hit.etag)
				if req.Header.Get("If-None-Match") == hit.etag {
					w.WriteHeader(304)
					return
				}
				w.WriteHeader(200)
				if req.Method != "HEAD" {
					_, _ = w.Write(hit.body)
				}
				return
			}
		}
		r := &core.Request{R: req, W: w, App: s.App, DB: s.App.DB, RequestID: w.Header().Get("X-Request-Id")}
		var content bytes.Buffer
		var data any
		status := 200
		err := r.Guard(access)
		if err == nil {
			data, err = load(r)
			if err == nil && data == core.Written {
				return
			}
		}
		if err == nil {
			err = s.Templates.ExecuteTemplate(&content, name, data)
		}
		if err != nil {
			status = 500
			msg := "页面暂时无法打开。"
			var domain *core.Error
			if errors.As(err, &domain) {
				status = domain.Status
				msg = domain.Message
			} else {
				slog.Error("page failed", "template", name, "error", err, "id", r.RequestID)
			}
			if status == 401 && pattern != "/onboarding" {
				http.Redirect(w, req, "/onboarding?returnTo="+url.QueryEscape(req.URL.RequestURI()), http.StatusSeeOther)
				return
			}
			content.Reset()
			fmt.Fprintf(&content, `<h1>%d</h1><p>%s</p><a href="/">返回首页</a>`, status, template.HTMLEscapeString(msg))
		}
		forum, err := s.App.Enabled("forum.enabled", true)
		if err != nil {
			http.Error(w, "服务不可用", 503)
			return
		}
		category, _, _ := strings.Cut(name, "-")
		module := category + ".js"
		if !s.assets[module] {
			module = "site.js"
		}
		var styles []string
		for _, n := range []string{"globals.css", "site.css", category + ".css"} {
			if s.assets[n] {
				styles = append(styles, s.Prefix+n)
			}
		}
		nav := []core.M{}
		for _, n := range [][2]string{{"/plugins", "插件"}, {"/packs", "整合包"}, {"/reviews", "评测"}} {
			nav = append(nav, core.M{"url": n[0], "label": n[1], "active": req.URL.Path == n[0] || strings.HasPrefix(req.URL.Path, n[0]+"/")})
		}
		initial := "空"
		if trimmed := strings.TrimSpace(r.Nickname); trimmed != "" {
			for _, ch := range trimmed {
				initial = strings.ToUpper(string(ch))
				break
			}
		}
		ctx := core.M{
			"title":       title,
			"body":        template.HTML(content.String()),
			"nav":         nav,
			"styles":      styles,
			"base":        s.Prefix,
			"module":      module,
			"user":        r.UserID,
			"userName":    r.Nickname,
			"userAvatar":  r.AvatarURL,
			"userInitial": initial,
			"admin":       r.Role == "admin",
			"returnTo":    req.URL.RequestURI(),
			"forum":       forum,
			"forumActive": req.URL.Path == "/forum" || strings.HasPrefix(req.URL.Path, "/forum/"),
		}
		var out bytes.Buffer
		if err = s.Templates.ExecuteTemplate(&out, "layout", ctx); err != nil {
			slog.Error("layout failed", "err", err)
			http.Error(w, "页面渲染失败", 500)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'")
		if status == 200 && s.assets["speculation.json"] {
			h.Set("Speculation-Rules", `"`+s.Prefix+`speculation.json"`)
		}
		if status == 200 && access == core.Public && req.URL.RawQuery == "" && req.Header.Get("Cookie") == "" && req.Header.Get("Authorization") == "" && h.Get("Set-Cookie") == "" {
			if isPublicCacheablePage(pattern) {
				h.Set("Cache-Control", "public, max-age=0, s-maxage=60, stale-while-revalidate=600")
				h.Set("Vary", "Cookie, Authorization")
				h.Del("X-Request-Id")
				tag := fmt.Sprintf(`W/"%x"`, sha256.Sum256(out.Bytes()))
				h.Set("ETag", tag)
				if cacheable {
					s.cache.set(pattern, out.Bytes(), tag, epoch)
				}
				if req.Header.Get("If-None-Match") == tag {
					w.WriteHeader(304)
					return
				}
			}
		}
		w.WriteHeader(status)
		if req.Method != "HEAD" {
			_, _ = w.Write(out.Bytes())
		}
	})
}
