package catalog

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"review/internal/core"
	"strings"
	"testing"
)

type fakeTransport func(*http.Request) (int, any)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	status, data := f(r)
	if status == 0 {
		return nil, errors.New("simulated transport error")
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(encode(data))), Header: make(http.Header), Request: r}, nil
}

// All tests are sequential. The only transport installed while the offline
// gate is open is this in-memory stub: no DNS, sockets, or live credentials.
func stub(t *testing.T, f fakeTransport) {
	t.Helper()
	prior := http.DefaultTransport
	http.DefaultTransport = f
	t.Cleanup(func() { http.DefaultTransport = prior })
	t.Setenv("DSH_REVIEW_CATALOG_OFFLINE", "0")
}
func pkg(name string, bundle any) M {
	s := base64.StdEncoding.EncodeToString([]byte(encode(M{"name": name, "version": "1.2.3", "author": M{"name": "作者"}, "dsh": M{"bundle": bundle}})))
	return M{"content": s[:7] + "\n" + s[7:], "encoding": "base64"}
}

const rawURL = "https://github.com/test/repo"

func repositoryFixture() M {
	return M{"id": 17, "full_name": "test/repo", "name": "repo", "html_url": rawURL, "archived": false, "description": "仓库", "topics": []any{" Memory ", "memory", 9}, "owner": M{"login": "test", "avatar_url": "https://example.test/avatar"}, "updated_at": "2025-01-01T00:00:00Z", "default_branch": "main"}
}
func TestParseURL(t *testing.T) {
	for raw, want := range map[string]string{rawURL: ".", rawURL + ".GiT/": ".", rawURL + "/tree/main/": ".", rawURL + "/tree/feature/Pack/Ab": "Pack/Ab", "http://www.github.com/a/b/tree/ref/sub?foo=1": "sub"} {
		if _, _, dir, e := ParseImportURL(raw); e != nil || dir != want {
			t.Fatal(raw, dir, e)
		}
	}
	for _, raw := range []string{"", "garbage", "ssh://github.com/a/b", "https://example.test/x/y", "https://github.com/user", "https://github.com/-a/b", rawURL + "/issues", rawURL + "/blob/main/package.json"} {
		if _, _, _, e := ParseImportURL(raw); e == nil {
			t.Fatal(raw)
		}
	}
}
func TestAdmissionAndImport(t *testing.T) {
	a := setup(t)
	calls := 0
	name := "中文 🧪"
	t.Setenv("GITHUB_TOKEN", "test-only")
	stub(t, func(r *http.Request) (int, any) {
		calls++
		if r.Header.Get("Authorization") != "Bearer test-only" || r.URL.Host != "api.github.com" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			t.Fatal("incorrect request headers")
		}
		switch r.URL.Path {
		case "/repos/test/repo":
			return 200, repositoryFixture()
		case "/repos/test/repo/contents/Some/package.json":
			return 200, pkg(name, M{"patch": []string{"../config.yml", "./not-checked"}})
		case "/repos/test/repo/contents/config.yml":
			return 200, M{"type": "file"}
		default:
			t.Fatal(r.URL)
			return 0, nil
		}
	})
	raw := rawURL + "/tree/main/Some"
	body := encode(M{"url": raw, "requestKey": "k"})
	m := a.call("POST", "plugins", "user", body, 201)
	if m["created"] != true || m["replayed"] != false || calls != 3 {
		t.Fatal(m, calls)
	}
	id := text(m["pluginId"])
	detail, e := Detail(a.DB, id)
	if e != nil || detail["displayName"] != name || detail["authorLogin"] != "作者" || detail["description"] != "仓库" || len(detail["topics"].([]string)) != 1 {
		t.Fatal(detail, e)
	}
	m = a.call("POST", "plugins", "user", body, 201)
	if m["replayed"] != true || m["pluginId"] != id || calls != 3 {
		t.Fatal(m, calls)
	}
	a.call("POST", "plugins", "user", encode(M{"url": rawURL, "requestKey": "k"}), 409)
	a.check(`SELECT points FROM rate_limiter_flexible WHERE key LIKE '%plugin_submission:user'`, 1)
	a.exec(`INSERT INTO plugin_field_overrides(id,plugin_id,field_key,value,updated_by,reason,updated_at) VALUES('ov',?,'display_name','corrected','admin','why',1)`, id)
	name = "different"
	m = a.call("POST", "plugins", "user", encode(M{"url": raw, "requestKey": "k2"}), 201)
	if m["created"] != false || m["pluginId"] != id {
		t.Fatal(m)
	}
	a.check(`SELECT count(*) FROM plugins WHERE display_name='中文 🧪'`, 1)
	detail, e = Detail(a.DB, id)
	if e != nil || detail["displayName"] != "corrected" {
		t.Fatal(detail, e)
	}
	a.exec(`INSERT INTO configuration_revisions VALUES('rev1',1,1,'{}','{}','test',NULL,1);INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES('rate_limits.plugin_submissions_per_hour','2','rev1',1)`)
	a.call("POST", "plugins", "user", body, 429)
	if calls != 6 {
		t.Fatal(calls)
	}
	r := &core.Request{R: httptest.NewRequest("POST", "/", nil), DB: a.DB, UserID: "admin", Role: "admin", Status: "active"}
	run := NewImportRunner(r, 3)
	if plugin, msg, e := run(raw, "", true); e != nil || plugin != "" || !strings.Contains(msg, "预演通过") {
		t.Fatal(plugin, msg, e)
	}
	if _, _, e = run(raw, "2", false); e == nil || e.(*core.Error).Code != "budget_exhausted" {
		t.Fatal(e)
	}
	if plugin, _, e := ImportPlugin(r, raw, "apply", false); e != nil || plugin != id {
		t.Fatal(plugin, e)
	}
	a.check(`SELECT count(*) FROM operation_records WHERE action_type='catalog.accept_plugin_submission'`, 3)
}
func TestAdmissionRefusals(t *testing.T) {
	a := setup(t)
	mode := ""
	stub(t, func(r *http.Request) (int, any) {
		if r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected token")
		}
		if r.URL.Path == "/repos/test/repo" {
			repo := repositoryFixture()
			switch mode {
			case "missing":
				return 404, nil
			case "archived":
				repo["archived"] = true
			case "id":
				delete(repo, "id")
			case "network":
				return 0, nil
			case "quota":
				return 403, M{"message": "rate limit exceeded"}
			}
			return 200, repo
		}
		if strings.Contains(r.URL.Path, "/git/trees/") {
			return 200, M{"tree": []M{{"type": "blob", "path": "src/package.json"}}}
		}
		if strings.HasSuffix(r.URL.Path, "package.json") {
			if mode == "hint" && !strings.Contains(r.URL.Path, "/src/") {
				return 404, nil
			}
			if mode == "empty" {
				return 200, pkg("x", M{})
			}
			if mode == "bad" {
				return 200, M{"content": "!?"}
			}
			return 200, pkg("name", "./patch.yml")
		}
		if mode == "dir" {
			return 200, []M{}
		}
		return 404, nil
	})
	for k, status := range map[string]int{"missing": 400, "archived": 404, "network": 503, "quota": 503, "id": 503, "hint": 400, "empty": 400, "bad": 400, "dir": 400, "absent": 400} {
		mode = k
		m := a.call("POST", "plugins", "user", encode(M{"url": rawURL, "requestKey": k}), status)
		if k == "hint" && !strings.Contains(text(m["message"]), "tree/HEAD/src") {
			t.Fatal(m)
		}
		if k == "quota" && !strings.Contains(text(m["message"]), "rate limit exceeded") {
			t.Fatal(m)
		}
	}
	a.check(`SELECT count(*) FROM repositories`, 0)
	a.check(`SELECT count(*) FROM plugins`, 0)
	a.check(`SELECT count(*) FROM operation_records`, 0)
	a.check(`SELECT points FROM rate_limiter_flexible WHERE key LIKE '%plugin_submission:user'`, 0)
}
