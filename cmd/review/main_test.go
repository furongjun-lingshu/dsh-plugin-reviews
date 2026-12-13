package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"review/internal/core"
	"strings"
	"testing"
)

func TestRouteParity(t *testing.T) {
	a := core.TestApp(t)
	s, e := routes(a)
	if e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile("../../docs/go-baseline.json")
	if e != nil {
		t.Fatal(e)
	}
	var old struct {
		Routes []struct{ Method, Path string }
		Pages  []struct{ Path string }
	}
	if e = json.Unmarshal(raw, &old); e != nil {
		t.Fatal(e)
	}
	if len(old.Routes) != 138 || len(old.Pages) != 48 {
		t.Fatal("baseline missing")
	}
	for _, v := range old.Routes {
		key := v.Method + " " + v.Path
		if _, ok := a.Routes[key]; !ok {
			t.Error("missing", key)
		}
	}
	for _, p := range old.Pages {
		if _, ok := s.Pages[p.Path]; !ok {
			t.Error("missing page", p.Path)
		}
	}
	t.Logf("registered %d HTTP operations, %d pages", len(a.Routes), len(s.Pages))
}
func TestCache(t *testing.T) {
	a := core.TestApp(t)
	s, e := routes(a)
	if e != nil {
		t.Fatal(e)
	}
	get := func(path, cookie, auth, etag string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Header.Set("Cookie", cookie)
		req.Header.Set("Authorization", auth)
		req.Header.Set("If-None-Match", etag)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		return w
	}
	for _, p := range []string{"/", "/plugins", "/packs", "/reviews", "/featured", "/spec"} {
		w := get(p, "", "", "")
		tag := w.Header().Get("ETag")
		if w.Code != 200 || tag == "" || !strings.Contains(w.Header().Get("Cache-Control"), "s-maxage=") || !strings.Contains(w.Body.String(), s.Prefix) {
			t.Errorf("%s %d %v", p, w.Code, w.Header())
		}
		if get(p, "", "", tag).Code != 304 {
			t.Error("validator", p)
		}
		for _, w := range []*httptest.ResponseRecorder{get(p, "dsh_session_dev=invalid", "", tag), get(p, "", "Bearer dummy", tag), get(p+"?q=text", "", "", tag)} {
			if w.Code == 304 || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
				t.Error("unsafe cache", p, w.Header())
			}
		}
	}
	for _, p := range []string{"/me", "/admin", "/api/session", "/api/health", "/media/missing/DISPLAY", "/forum", "/not-a-page", "/reviews/unknown"} {
		w := get(p, "", "", "")
		if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
			t.Error("unsafe cache", p, w.Header())
		}
	}
	for _, name := range []string{"site.js", "theme.js", "globals.css", "site.css", "member.js", "forum.js", "directory.js", "reviews.js", "community.js"} {
		w := get(s.Prefix+name, "", "", "")
		if w.Code != 200 || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
			t.Error("asset", name, w.Code)
		}
		if name == "globals.css" && w.Header().Get("Content-Encoding") != "gzip" {
			t.Error("css compression")
		}
	}
}
