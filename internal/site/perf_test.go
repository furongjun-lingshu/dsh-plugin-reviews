package site

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPageCacheAndInvalidation(t *testing.T) {
	f := directoryTest(t)
	f.app.NoPageCache = false

	// Cold anonymous render populates cache
	r1 := httptest.NewRecorder()
	f.app.ServeHTTP(r1, httptest.NewRequest("GET", "/", nil))
	if r1.Code != 200 || !strings.Contains(r1.Header().Get("Cache-Control"), "stale-while-revalidate=") {
		t.Fatalf("unexpected cold response: %d %v", r1.Code, r1.Header())
	}
	if r1.Header().Get("Speculation-Rules") == "" {
		t.Fatal("missing Speculation-Rules header")
	}
	etag := r1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	// Second anonymous request hits in-memory cache and supports 304
	req304 := httptest.NewRequest("GET", "/", nil)
	req304.Header.Set("If-None-Match", etag)
	r2 := httptest.NewRecorder()
	f.app.ServeHTTP(r2, req304)
	if r2.Code != 304 {
		t.Fatalf("expected 304 on cached ETag, got %d", r2.Code)
	}

	// Authenticated request must bypass anonymous cache completely
	reqAuth := httptest.NewRequest("GET", "/", nil)
	reqAuth.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: "user"})
	rAuth := httptest.NewRecorder()
	f.app.ServeHTTP(rAuth, reqAuth)
	if !strings.Contains(rAuth.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("authenticated request leaked public cache: %v", rAuth.Header())
	}

	// Non-GET mutation invalidates cache epoch immediately
	before := f.app.CacheEpoch.Load()
	f.app.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/api/session", nil))
	if f.app.CacheEpoch.Load() <= before {
		t.Fatal("mutation did not bump CacheEpoch")
	}
}

func TestAvatarSanitization(t *testing.T) {
	good, ok := sanitizeGithubAvatar("https://avatars.githubusercontent.com/u/121547321?v=4")
	if !ok || good != "https://avatars.githubusercontent.com/u/121547321?s=96&v=4" {
		t.Fatalf("unexpected normalized avatar: %q %v", good, ok)
	}
	for _, bad := range []string{
		"",
		"http://avatars.githubusercontent.com/u/1",
		"https://evil.example/u/1",
		"https://avatars.githubusercontent.com:8443/u/1",
		"https://avatars.githubusercontent.com/u/1/../../etc/passwd",
		"https://127.0.0.1/u/1",
	} {
		if _, ok := sanitizeGithubAvatar(bad); ok {
			t.Fatalf("should reject unsafe avatar url %q", bad)
		}
	}
	// SSRF probe against live mux must return 404
	f := directoryTest(t)
	rec := httptest.NewRecorder()
	f.app.ServeHTTP(rec, httptest.NewRequest("GET", "/avatar?u=http://127.0.0.1:3100/api/health", nil))
	if rec.Code != 404 {
		t.Fatalf("expected 404 for unsafe avatar target, got %d", rec.Code)
	}
}
