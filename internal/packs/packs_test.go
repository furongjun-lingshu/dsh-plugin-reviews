package packs

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"review/internal/core"
)

type fixture struct {
	t   *testing.T
	app *core.App
	v   *verifier
}

func setup(t *testing.T) *fixture {
	t.Helper()
	a := core.TestApp(t)
	t.Setenv("REVIEW_PACK_VERIFY_ONLINE", "0")
	v := newVerifier()
	register(a, v)
	f := &fixture{t, a, v}
	f.exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,created_at,updated_at) VALUES('repo','1','a/repo','https://example.invalid',1,1);
 INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES('one','repo','.',1,1),('two','repo','dir',1,1),('three','repo','other',1,1)`)
	for _, id := range []string{"owner", "reader", "admin"} {
		role := "user"
		if id == "admin" {
			role = "admin"
		}
		f.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, id, id, role)
		expiry := core.Now() + 600000
		f.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, id, id, core.Digest(id), expiry, expiry)
	}
	t.Cleanup(func() { f.count(0, "SELECT count(*) FROM pragma_foreign_key_check") })
	return f
}
func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, e := f.app.DB.Exec(q, args...); e != nil {
		f.t.Fatal(e)
	}
}
func (f *fixture) count(want int, q string, args ...any) {
	f.t.Helper()
	var n int
	if e := f.app.DB.QueryRow(q, args...).Scan(&n); e != nil || n != want {
		f.t.Fatalf("%s: got %d want %d error %v", q, n, want, e)
	}
}
func (f *fixture) call(method, url, user string, b M, want int, key ...string) M {
	f.t.Helper()
	payload := ""
	if b != nil {
		payload = encode(b)
	}
	req := httptest.NewRequest(method, "/api/"+url, strings.NewReader(payload))
	if user != "" {
		req.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: user})
	}
	if len(key) > 0 {
		req.Header.Set("Idempotency-Key", key[0])
	}
	rec := httptest.NewRecorder()
	f.app.ServeHTTP(rec, req)
	out := decodeMap(rec.Body.String())
	if rec.Code != want || out["ok"] != (want < 400) {
		f.t.Fatalf("%s %s as %s: %d instead of %d: %s", method, url, user, rec.Code, want, rec.Body)
	}
	data, _ := out["data"].(M)
	return data
}
func input() M {
	return M{"title": "测试包%_", "purpose": "提高工作效率", "bodyMarkdown": "这是足够长的组合使用说明，先配置环境，再进行任务编排。", "dshVersion": M{"kind": "unknown"}, "testStatus": "untested", "items": []any{plugin("one", nil)}}
}
func plugin(id string, target M) M {
	return M{"pluginId": id, "pluginVersion": M{"kind": "known", "value": "1.0.0"}, "installTarget": target}
}
func (f *fixture) draft(b M) (string, string) {
	f.t.Helper()
	created := f.call("POST", "packs", "owner", b, 201)
	return "packs/" + text(created["packId"]), "pack-releases/" + text(created["releaseId"])
}
func first(data M) M { return data["items"].([]any)[0].(M) }
func TestLifecycle(t *testing.T) {
	f := setup(t)
	b := input()
	b["bodyMarkdown"] = "太短"
	f.call("POST", "packs", "", b, 401)
	p, l := f.draft(b)
	f.call("GET", p, "", nil, 404)
	f.call("GET", l, "reader", nil, 403)
	f.call("POST", l+"/submit", "reader", nil, 403)
	f.call("DELETE", l, "admin", nil, 403)
	if got := f.call("GET", "packs", "", nil, 200); got["total"] != float64(0) {
		t.Fatal(got)
	}
	if got := first(f.call("GET", "me/packs", "owner", nil, 200)); got["reviewStatus"] != "draft" || got["releaseNumber"] != nil {
		t.Fatal(got)
	}
	f.call("POST", l+"/helpful", "reader", nil, 404)
	f.call("POST", p+"/favorite", "reader", nil, 404)
	if got := f.call("POST", l+"/submit", "owner", nil, 200); got["outcome"] != "needs_info" {
		t.Fatal(got)
	}
	f.count(1, `SELECT count(*) FROM notifications WHERE actor_id=?`, systemID)
	f.call("PATCH", l, "reader", input(), 403)
	f.call("PATCH", l, "owner", input(), 200)
	if got := f.call("POST", l+"/submit", "owner", nil, 200); got["outcome"] != "pass" || got["releaseNumber"] != float64(1) {
		t.Fatal(got)
	}
	f.call("PATCH", l, "owner", b, 409)
	f.call("DELETE", l, "owner", nil, 409)
	f.call("POST", l+"/submit", "owner", nil, 409)
	if got := f.call("GET", "packs?q=%25_&page_size=999", "", nil, 200); got["total"] != float64(1) || got["page_size"] != float64(50) {
		t.Fatal(got)
	}
	f.exec("UPDATE repositories SET full_name='other/name'")
	before := f.call("GET", p, "", nil, 200)["selected"].(M)
	if first(before)["repositoryFullName"] != "a/repo" || first(before)["command"] != nil {
		t.Fatal(before)
	}
	b = input()
	b["title"] = "第二版"
	b["purpose"] = "参考说明 https://example.invalid"
	f.call("POST", p+"/releases", "reader", b, 403)
	second := f.call("POST", p+"/releases", "owner", b, 201)
	rid := text(second["releaseId"])
	l2 := "pack-releases/" + rid
	if got := f.call("POST", l2+"/submit", "owner", nil, 200); got["outcome"] != "manual" {
		t.Fatal(got)
	}
	f.call("PATCH", l2, "owner", b, 409)
	f.call("GET", "admin/packs", "owner", nil, 403)
	if first(f.call("GET", "admin/packs", "admin", nil, 200))["releaseId"] != rid {
		t.Fatal("queue")
	}
	f.call("POST", l2+"/review", "owner", M{"action": "approve"}, 403)
	if got := f.call("POST", l2+"/review", "admin", M{"action": "approve"}, 200); got["releaseNumber"] != float64(2) {
		t.Fatal(got)
	}
	f.call("POST", l2+"/review", "admin", M{"action": "approve"}, 409)
	if encode(before) != encode(f.call("GET", p+"?v=1", "", nil, 200)["selected"]) {
		t.Fatal("old snapshot changed")
	}
	withdraw := p + "/releases/" + rid + "/withdraw"
	f.call("POST", withdraw, "reader", M{}, 403)
	f.call("POST", withdraw, "owner", M{}, 200)
	f.call("POST", withdraw, "owner", M{}, 409)
	if got := f.call("GET", p, "", nil, 200); got["fellBack"] != true || encode(got["selected"]) != encode(before) {
		t.Fatal(got)
	}
	if got := f.call("GET", p+"?v=2", "", nil, 200); got["requestedUnavailable"] != true || got["selected"] != nil || strings.Contains(encode(got), "第二版") {
		t.Fatal(got)
	}
	if got := f.call("GET", p+"?v=2", "owner", nil, 200); got["selected"] == nil {
		t.Fatal(got)
	}
	f.count(1, `SELECT count(*) FROM operation_records WHERE action_type='pack.release.approve'`)
}
func TestValidationLimitAndReceipt(t *testing.T) {
	f := setup(t)
	f.exec(`INSERT INTO configuration_revisions VALUES('v',1,1,'{}','{}','test',NULL,1);INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES('rate_limits.plugin_submissions_per_hour','1','v',1)`)
	for key, val := range map[string]any{"testStatus": "tested", "purpose": " ", "title": strings.Repeat("🙂", 41), "items": []any{plugin("one", nil), plugin("one", nil)}, "dshVersion": M{"kind": "known"}} {
		b := input()
		b[key] = val
		f.call("POST", "packs", "owner", b, 400)
	}
	b := input()
	b["items"] = []any{plugin("one", M{"kind": "npm", "packageName": "foo", "version": "1;unsafe"})}
	f.call("POST", "packs", "owner", b, 400)
	b["items"] = []any{plugin("missing", nil)}
	f.call("POST", "packs", "owner", b, 404)
	f.count(0, "SELECT count(*) FROM plugin_packs")
	f.count(0, "SELECT count(*) FROM content_entities")
	x := f.call("POST", "packs", "owner", input(), 201, "one")
	y := f.call("POST", "packs", "owner", input(), 201, "one")
	if encode(x) != encode(y) {
		t.Fatal(x, y)
	}
	f.call("POST", "packs", "owner", b, 409, "one")
	f.call("POST", "packs", "owner", input(), 429)
	f.count(1, "SELECT count(*) FROM plugin_packs")
	f.count(1, "SELECT points FROM rate_limiter_flexible")
}
func TestInteractions(t *testing.T) {
	f := setup(t)
	p, l := f.draft(input())
	f.call("POST", l+"/submit", "owner", nil, 200)
	for range 2 {
		if got := f.call("POST", p+"/favorite", "reader", nil, 200, "same"); got["favorited"] != true {
			t.Fatal(got)
		}
		if got := f.call("POST", l+"/helpful", "reader", nil, 200, "same"); got["helpful"] != true {
			t.Fatal(got)
		}
	}
	f.count(1, `SELECT count(*) FROM pack_favorites f JOIN favorite_folders d ON d.id=f.folder_id WHERE d.target_kind='pack' AND d.is_default=1`)
	if got := f.call("GET", l+"/helpful", "", nil, 200); got["helpful"] != false || got["count"] != float64(1) {
		t.Fatal(got)
	}
	if got := f.call("GET", p, "reader", nil, 200); got["favoritedByMe"] != true || got["favoriteCount"] != float64(1) {
		t.Fatal(got)
	}
	f.call("POST", p+"/favorite", "reader", nil, 200)
	f.call("POST", l+"/helpful", "reader", nil, 200)
	f.count(0, "SELECT count(*) FROM pack_favorites")
	f.count(0, "SELECT count(*) FROM pack_release_helpful_votes")
	b := M{"title": "评价", "bodyMarkdown": "**内容**", "dshVersion": "bad"}
	f.call("POST", l+"/reviews", "reader", b, 400)
	b["dshVersion"] = `{"kind":"unknown"}`
	id := text(f.call("POST", l+"/reviews", "reader", b, 201)["reviewId"])
	if got := first(f.call("GET", l+"/reviews", "", nil, 200)); got["reviewId"] != id {
		t.Fatal(got)
	}
	if got := f.call("GET", "pack-reviews/"+id, "", nil, 200); !strings.Contains(text(got["bodyHtml"]), "<strong>") {
		t.Fatal(got)
	}
	f.exec(`UPDATE content_entities SET hidden_at=2,hidden_reason='x',hidden_by='admin',visibility_control_version=1 WHERE id=?`, strings.TrimPrefix(l, "pack-releases/"))
	f.call("GET", "pack-reviews/"+id, "", nil, 404)
	f.call("POST", l+"/reviews", "reader", b, 404)
	f.call("POST", p+"/favorite", "reader", nil, 404)
	f.call("POST", l+"/helpful", "reader", nil, 404)
	if got := f.call("GET", p, "", nil, 200); got["selected"] != nil || strings.Contains(encode(got), "评价") {
		t.Fatal(got)
	}
}
func TestAppealAndDelete(t *testing.T) {
	f := setup(t)
	b := input()
	b["purpose"] = "参考说明 www.example.invalid"
	_, l := f.draft(b)
	msg := M{"message": "申请重新审核"}
	f.call("POST", l+"/appeals", "owner", msg, 409)
	f.call("POST", l+"/submit", "owner", nil, 200)
	f.call("POST", l+"/review", "admin", M{"action": "reject", "note": "不适合"}, 200)
	f.call("POST", l+"/appeals", "reader", msg, 403)
	f.call("GET", l+"/appeals", "reader", nil, 403)
	for _, decision := range []string{"uphold", "overturn"} {
		id := text(f.call("POST", l+"/appeals", "owner", msg, 200)["appealId"])
		f.call("POST", l+"/appeals", "owner", msg, 409)
		if first(f.call("GET", "admin/pack-appeals", "admin", nil, 200))["snapshotNote"] != "不适合" {
			t.Fatal("snapshot")
		}
		endpoint := "admin/pack-appeals/" + id
		f.call("POST", endpoint, "owner", M{}, 403)
		f.call("POST", endpoint, "admin", M{"decision": "uphold"}, 400)
		reply := M{"decision": decision, "note": "已处理"}
		f.call("POST", endpoint, "admin", reply, 200)
		f.call("POST", endpoint, "admin", reply, 409)
	}
	if first(f.call("GET", l+"/appeals", "owner", nil, 200))["state"] != "overturned" {
		t.Fatal("state")
	}
	f.count(2, `SELECT count(*) FROM operation_records WHERE action_type='pack.appeal.resolve'`)
	f.count(2, `SELECT count(*) FROM notifications WHERE deduplication_key LIKE 'pack_appeal_%'`)
	f.count(1, "SELECT last_release_number FROM plugin_packs")
	_, draft := f.draft(b)
	f.call("POST", draft+"/submit", "owner", nil, 200)
	f.call("DELETE", draft, "owner", nil, 200)
	f.count(1, "SELECT count(*) FROM plugin_packs")
}

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestChecks(t *testing.T) {
	f := setup(t)
	for _, mode := range []string{"pass", "missing", "offline", "stale"} {
		t.Run(mode, func(t *testing.T) {
			b := input()
			b["items"] = []any{plugin("one", M{"kind": "npm", "packageName": "@test/pkg", "version": "1.0.0"}), plugin("two", M{"kind": "github", "repository": "foo/bar", "commit": "ABCDEF12", "pluginPath": "other"}), plugin("three", nil)}
			p, l := f.draft(b)
			id := strings.TrimPrefix(l, "pack-releases/")
			req := httptest.NewRequest("POST", "/", nil)
			req.SetPathValue("releaseId", id)
			r := &request{DB: f.app.DB, R: req, UserID: "owner"}
			err := core.Transaction(r, func(tx *sql.Tx) error {
				got, e := submit(r, tx, nil)
				if got["outcome"] != "verifying" {
					t.Fatal(got, e)
				}
				return e
			})
			if err != nil {
				t.Fatal(err)
			}
			f.v.client = &http.Client{Transport: fakeTransport(func(r *http.Request) (*http.Response, error) {
				code, body := 200, `{}`
				switch r.URL.Host + r.URL.Path {
				case "registry.npmjs.org/@test/pkg":
					if mode != "missing" {
						body = `{"versions":{"1.0.0":{}}}`
					}
					if mode == "stale" {
						f.call("POST", l+"/review", "admin", M{"action": "reject"}, 200)
					}
				case "api.github.com/repos/foo/bar/commits/abcdef12":
				case "api.github.com/repos/foo/bar/contents/other":
					code = 404
				default:
					t.Fatal(r.URL)
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			if mode == "offline" {
				f.v.client = nil
			}
			if e := f.v.run(t.Context(), f.app.DB, id); e != nil {
				t.Fatal(e)
			}
			state := f.call("GET", l, "owner", nil, 200)
			switch mode {
			case "pass":
				if state["reviewStatus"] != "published" {
					t.Fatal(state)
				}
				cmds := f.call("GET", p, "", nil, 200)["selected"].(M)["commands"].(M)
				if cmds["pendingCount"] != float64(1) || !strings.Contains(text(cmds["copyAll"]), "@test/pkg@1.0.0 --save-exact\ndsh plugin --profile <profile> add github:foo/bar#abcdef12 --save-exact") {
					t.Fatal(cmds)
				}
			case "missing":
				if state["autoCheckResult"] != "needs_info" || state["reviewStatus"] != "rejected" {
					t.Fatal(state)
				}
			case "offline":
				if state["autoCheckResult"] != "manual" || state["reviewStatus"] != "pending" {
					t.Fatal(state)
				}
			case "stale":
				if state["reviewStatus"] != "rejected" || state["releaseNumber"] != nil {
					t.Fatal(state)
				}
			}
		})
	}
}
func TestSubmitAsync(t *testing.T) {
	f := setup(t)
	called := make(chan struct{}, 1)
	f.v.slots = make(chan struct{}, 1)
	f.v.client = &http.Client{Transport: fakeTransport(func(*http.Request) (*http.Response, error) {
		called <- struct{}{}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"versions":{"1.0.0":{}}}`))}, nil
	})}
	b := input()
	b["items"] = []any{plugin("one", M{"kind": "npm", "packageName": "name", "version": "1.0.0"})}
	_, l := f.draft(b)
	if got := f.call("POST", l+"/submit", "owner", nil, 200); got["outcome"] != "verifying" {
		t.Fatal(got)
	}
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("verification never started")
	}
	select {
	case f.v.slots <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("verification didn't finish")
	}
	f.count(1, `SELECT count(*) FROM plugin_pack_releases WHERE review_status='published'`)
}
