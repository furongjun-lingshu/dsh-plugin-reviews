package site

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	githubAvatarPath = regexp.MustCompile(`^/(u/\d+|[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?)$`)
	avatarHTTPClient = &http.Client{Timeout: 6 * time.Second}
)

const (
	avatarMaxBytes = 256 << 10 // 256 KiB cap for 96px avatars
	avatarDiskTTL  = 7 * 24 * time.Hour
	avatarRAMMax   = 256
)

type avatarEntry struct {
	data        []byte
	contentType string
	etag        string
	expiresAt   time.Time
}

type avatarCache struct {
	mu      sync.RWMutex
	entries map[string]avatarEntry
	dir     string
}

func newAvatarCache(mediaDir string) *avatarCache {
	dir := ""
	if mediaDir != "" {
		dir = filepath.Join(mediaDir, "avatar-cache")
	}
	return &avatarCache{
		entries: make(map[string]avatarEntry, 64),
		dir:     dir,
	}
}

// sanitizeGithubAvatar validates that raw is strictly a GitHub avatar URL and
// normalizes it to request a compact 96px variant.
func sanitizeGithubAvatar(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 256 {
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Hostname(), "avatars.githubusercontent.com") || u.Port() != "" || u.User != nil {
		return "", false
	}
	if !githubAvatarPath.MatchString(u.Path) {
		return "", false
	}
	q := url.Values{}
	if v := u.Query().Get("v"); v != "" && len(v) <= 8 {
		allDigits := true
		for _, r := range v {
			if r < '0' || r > '9' {
				allDigits = false
				break
			}
		}
		if allDigits {
			q.Set("v", v)
		}
	}
	q.Set("s", "96")
	return "https://avatars.githubusercontent.com" + u.Path + "?" + q.Encode(), true
}

// avatarURL rewrites GitHub avatar URLs to the local cached proxy endpoint so
// CDN edges serve tiny cached avatars instead of stalling on GitHub in China.
func avatarURL(raw any) string {
	s, ok := raw.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return ""
	}
	if normalized, valid := sanitizeGithubAvatar(s); valid {
		return "/avatar?u=" + url.QueryEscape(normalized)
	}
	return s
}

func (s *Site) registerAvatarProxy() {
	s.App.Mux.HandleFunc("GET /avatar", func(w http.ResponseWriter, r *http.Request) {
		normalized, ok := sanitizeGithubAvatar(r.URL.Query().Get("u"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		sum := sha256.Sum256([]byte(normalized))
		key := hex.EncodeToString(sum[:16])

		if e, hit := s.avatars.get(key); hit {
			writeAvatar(w, r, e)
			return
		}
		if os.Getenv("DSH_REVIEW_CATALOG_OFFLINE") == "1" {
			http.NotFound(w, r)
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, normalized, nil)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		req.Header.Set("User-Agent", "dsh-plugin-review/1.0")
		resp, err := avatarHTTPClient.Do(req)
		if err != nil {
			http.Error(w, "avatar upstream unavailable", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			http.NotFound(w, r)
			return
		}
		ct := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
		switch ct {
		case "image/png", "image/jpeg", "image/webp", "image/gif", "image/avif":
		default:
			http.NotFound(w, r)
			return
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, avatarMaxBytes+1))
		if err != nil || len(data) == 0 || len(data) > avatarMaxBytes {
			http.NotFound(w, r)
			return
		}
		entry := avatarEntry{
			data:        data,
			contentType: ct,
			etag:        `"` + key + `"`,
			expiresAt:   time.Now().Add(avatarDiskTTL),
		}
		s.avatars.put(key, entry)
		writeAvatar(w, r, entry)
	})
}

func (c *avatarCache) get(key string) (avatarEntry, bool) {
	now := time.Now()
	c.mu.RLock()
	e, ok := c.entries[key]
	c.mu.RUnlock()
	if ok && now.Before(e.expiresAt) {
		return e, true
	}
	if c.dir == "" {
		return avatarEntry{}, false
	}
	dataPath := filepath.Join(c.dir, key+".img")
	typePath := filepath.Join(c.dir, key+".ct")
	info, err := os.Stat(dataPath)
	if err != nil || now.Sub(info.ModTime()) > avatarDiskTTL {
		return avatarEntry{}, false
	}
	data, err := os.ReadFile(dataPath)
	if err != nil || len(data) == 0 {
		return avatarEntry{}, false
	}
	ctBytes, err := os.ReadFile(typePath)
	ct := strings.TrimSpace(string(ctBytes))
	if err != nil || ct == "" {
		ct = "image/png"
	}
	e = avatarEntry{
		data:        data,
		contentType: ct,
		etag:        `"` + key + `"`,
		expiresAt:   info.ModTime().Add(avatarDiskTTL),
	}
	c.storeRAM(key, e)
	return e, true
}

func (c *avatarCache) storeRAM(key string, e avatarEntry) {
	c.mu.Lock()
	if len(c.entries) >= avatarRAMMax {
		clear(c.entries)
	}
	c.entries[key] = e
	c.mu.Unlock()
}

func (c *avatarCache) put(key string, e avatarEntry) {
	c.storeRAM(key, e)
	if c.dir == "" {
		return
	}
	if err := os.MkdirAll(c.dir, 0755); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(c.dir, key+".ct"), []byte(e.contentType), 0644)
	_ = os.WriteFile(filepath.Join(c.dir, key+".img"), e.data, 0644)
}

func writeAvatar(w http.ResponseWriter, r *http.Request, e avatarEntry) {
	h := w.Header()
	h.Set("Content-Type", e.contentType)
	h.Set("Cache-Control", "public, max-age=604800, immutable")
	h.Set("ETag", e.etag)
	h.Del("X-Request-Id")
	if r.Header.Get("If-None-Match") == e.etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(e.data)
	}
}
