package catalog

import (
	"context"
	"net/http"
	"review/internal/core"
	"strings"
	"testing"
	"time"
)

func TestDiscovery(t *testing.T) {
	a := setup(t)
	const endpoint = "admin/discovery"
	a.call("POST", endpoint, "admin", `{"requestKey":"k","maxPlugins":201}`, 400)
	m := a.call("POST", endpoint, "admin", `{"requestKey":" k ","maxPlugins":22}`, 202)
	id := text(m["taskId"])
	if m["created"] != true || m["maxPlugins"] != float64(12) {
		t.Fatal(m)
	}
	m = a.call("POST", endpoint, "admin", `{"requestKey":"k"}`, 202)
	if m["taskId"] != id || m["created"] != false {
		t.Fatal(m)
	}
	var payload string
	if e := a.DB.QueryRow(`SELECT payload FROM background_tasks WHERE id=?`, id).Scan(&payload); e != nil {
		t.Fatal(e)
	}
	if e := Discover(a.DB, id, []byte(payload)); e == nil || e.(*core.Error).Code != "discovery_disabled" {
		t.Fatal(e)
	}
	now := time.Date(2026, 1, 1, 16, 0, 0, 0, time.UTC)
	if key, _, err := EnsureDaily(a.DB, now); err != nil || key != "" {
		t.Fatal(key, err)
	}
	calls := 0
	stub(t, func(r *http.Request) (int, any) {
		calls++
		switch r.URL.Path {
		case "/search/repositories":
			if r.URL.Query().Get("page") == "2" {
				return 200, M{"items": []M{}}
			}
			if r.URL.Query().Get("q") != defaultQuery {
				t.Fatal(r.URL)
			}
			return 200, M{"items": []M{repositoryFixture(), repositoryFixture()}}
		case "/repos/test/repo/git/trees/main":
			return 200, M{"tree": []M{{"type": "blob", "path": "examples/foo/package.json"}, {"type": "blob", "path": "pkg/package.json"}, {"type": "blob", "path": "node_modules/foo/package.json"}, {"type": "blob", "path": "broken/package.json"}}}
		case "/repos/test/repo":
			return 200, repositoryFixture()
		case "/repos/test/repo/contents/pkg/patch.yml":
			return 200, M{"type": "file"}
		case "/repos/test/repo/contents/broken/patch.yml":
			return 404, nil
		default:
			if strings.HasSuffix(r.URL.Path, "/package.json") {
				return 200, pkg("plug", "./patch.yml")
			}
			t.Fatal(r.URL)
			return 0, nil
		}
	})
	if e := Discover(a.DB, id, []byte(payload)); e != nil {
		t.Fatal(e)
	}
	m = a.call("GET", endpoint, "admin", "", 200)
	s := object(object(array(m["runs"])[0])["summary"])
	if s["accepted"] != float64(1) || s["created"] != float64(1) || s["searchedRepos"] != float64(1) || len(array(s["skipped"])) != 2 || s["requestsUsed"] != float64(calls) {
		t.Fatal(m, calls)
	}
	a.check(`SELECT count(*) FROM operation_records WHERE actor_kind='system' AND actor_user_id IS NULL AND task_id IS NOT NULL`, 2)
	a.check(`SELECT count(*) FROM rate_limiter_flexible`, 0)
	daily, created, e := EnsureDaily(a.DB, now)
	if e != nil || !created {
		t.Fatal(daily, created, e)
	}
	if k, c, e := EnsureDaily(a.DB, now); e != nil || k != daily || c {
		t.Fatal(k, c, e)
	}
	a.check(`SELECT count(*) FROM background_tasks WHERE requested_by IS NULL AND deduplication_key='daily:2026-01-02'`, 1)
	if e = Discover(a.DB, daily, []byte(`{"maxPlugins":1,"run_key":"daily:test"}`)); e != nil {
		t.Fatal(e)
	}
	a.check(`SELECT count(*) FROM background_tasks WHERE json_extract(progress,'$.refreshed')=1 AND json_extract(progress,'$.truncated')=1`, 1)
	a.check(`SELECT count(*) FROM plugins`, 1)
}
func TestDiscoveryFailureModes(t *testing.T) {
	a := setup(t)
	id := text(a.call("POST", "admin/discovery", "admin", `{"requestKey":"fail"}`, 202)["taskId"])
	for _, tc := range []struct {
		status   int
		msg      string
		attempts int
		partial  bool
	}{{429, "", 3, true}, {403, "rate limit", 3, true}, {403, "blocked", 1, false}, {500, "server", 3, false}, {0, "network", 3, false}, {404, "", 1, false}} {
		g := &github{ctx: context.Background(), transport: fakeTransport(func(*http.Request) (int, any) { return tc.status, M{"message": tc.msg} })}
		e := g.discover(a.DB, id, []byte(`{}`))
		if (e == nil) != tc.partial || g.used != tc.attempts {
			t.Fatal(tc, g.used, e)
		}
	}
	g := &github{ctx: context.Background(), transport: fakeTransport(func(r *http.Request) (int, any) {
		if strings.Contains(r.URL.Path, "/git/") {
			return 403, M{"message": "blocked"}
		}
		return 200, M{"items": []M{repositoryFixture()}}
	})}
	if e := g.discover(a.DB, id, []byte(`{"searchPages":1,"maxRequests":1}`)); e != nil || g.used != 1 {
		t.Fatal(e, g.used)
	}
	a.check(`SELECT count(*) FROM background_tasks WHERE json_extract(progress,'$.truncated')=1`, 1)
	g.used = 0
	if e := g.discover(a.DB, id, []byte(`{"search_pages":1}`)); e != nil {
		t.Fatal(e)
	}
	a.check(`SELECT count(*) FROM background_tasks WHERE json_extract(progress,'$.skipped[0].code')='target_unavailable'`, 1)
}
