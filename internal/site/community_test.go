package site

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/catalog"
	"review/internal/community"
	"review/internal/content"
	"review/internal/core"
	"review/internal/media"
	"review/internal/ops"
	"review/internal/packs"
)

func TestCommunityPages(t *testing.T) {
	a := core.TestApp(t)
	community.Register(a)
	catalog.Register(a)
	media.Register(a)
	content.Register(a)
	packs.Register(a)
	ops.Register(a)
	if _, e := New(a); e != nil {
		t.Fatal(e)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, e := a.DB.Exec(query, args...); e != nil {
			t.Fatal(e)
		}
	}
	for _, user := range []string{"user", "admin"} {
		exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, user, user, user)
		until := core.Now() + 3600000
		exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, user, user, core.Digest(user), until, until)
	}
	call := func(user, method, path, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if user != "" {
			req.AddCookie(&http.Cookie{Name: a.CookieName(), Value: user})
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s as %s: got %d; want %d: %s", path, user, w.Code, status, w.Body)
		}
		return w.Body.String()
	}
	page := func(user, path string, expected ...string) string {
		t.Helper()
		body := call(user, "GET", path, "", 200)
		for _, s := range expected {
			if !strings.Contains(body, s) {
				t.Errorf("%s: missing %q", path, s)
			}
		}
		for _, bad := range []string{"#ZgotmplZ", "&lt;no value&gt;", "<script>bad()"} {
			if strings.Contains(body, bad) {
				t.Errorf("%s contains %q", path, bad)
			}
		}
		return body
	}
	create := func(user, path, payload string) core.M {
		t.Helper()
		var result struct{ Data core.M }
		if e := json.Unmarshal([]byte(call(user, "POST", path, payload, 201)), &result); e != nil {
			t.Fatal(e)
		}
		return result.Data
	}
	for _, path := range []string{"/admin", "/admin/operations", "/admin/feedback", "/admin/feedback/t", "/admin/featured", "/admin/featured/1/edit", "/admin/imports", "/admin/imports/b"} {
		call("user", "GET", path, "", 403)
	}
	call("", "GET", "/feedback", "", 303)
	page("", "/featured", "还没有精选专栏", "登录后订阅")
	exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,is_archived,created_at,updated_at) VALUES('repo','1','demo/test','https://example.invalid',1,1,1);INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES('plug','repo','.',1,1);`)
	create("admin", "/api/admin/featured", `{"title":"第一期","theme":"主题","requestKey":"new"}`)
	page("admin", "/admin/featured", "第一期", "删除草稿")
	page("admin", "/featured/1", "草稿（仅管理员可见）")
	call("", "GET", "/featured/1", "", 404)
	call("", "GET", "/featured/subscription", "", 404)
	call("admin", "PATCH", "/api/admin/featured/1", `{"title":"第一期","theme":"主题","prefaceMd":"**前言**","expectedVersion":0,"items":[{"pluginId":"plug","summary":"简述","reason":"推荐","score":97}]}`, 200)
	page("admin", "/admin/featured/1/edit", "data-plugin=\"plug\"", "保存并发布")
	call("admin", "POST", "/api/admin/featured/1/publish", `{"expectedVersion":1}`, 200)
	page("", "/featured/1", "demo/test", "已归档", "<strong>前言</strong>", "97")
	page("user", "/featured", "第一期", "订阅精选")
	ticket := create("user", "/api/feedback", `{"kind":"bug","title":"测试反馈","body":"<script>bad()</script>","contextJson":"{\"ua\":\"private-agent\"}"}`)["ticketId"].(string)
	page("user", "/feedback?from=%2Fplugins", "测试反馈", "value=\"/plugins\"")
	if strings.Contains(page("user", "/feedback/"+ticket, "&lt;script&gt;bad()"), "private-agent") {
		t.Fatal("context exposed")
	}
	call("admin", "GET", "/feedback/"+ticket, "", 404)
	page("admin", "/admin/feedback?kind=bug", "测试反馈", "功能异常")
	page("admin", "/admin/feedback/"+ticket, "private-agent", "标记已修复")
	call("admin", "POST", "/api/admin/feedback/"+ticket+"/handle", `{"action":"fix","reason":"已更新"}`, 200)
	page("admin", "/admin/feedback/"+ticket, "重新打开", "已更新")
	batch := create("admin", "/api/admin/imports", `{"mode":"dry_run","manifest":"https://github.com/demo/test\ninvalid","requestKey":"check"}`)["batchId"].(string)
	page("admin", "/admin/imports", batch, "预演")
	page("admin", "/admin/imports/"+batch, "demo/test", "运行一轮", "第 2 行")
	call("admin", "GET", "/admin/imports/missing", "", 404)
	page("admin", "/admin/operations?actor=admin", "featured.publish", "/featured/1")
	page("admin", "/admin/operations?view=decisions", "审核决定")
	dashboard := page("admin", "/admin", "/admin/plugins/ownerships", "/admin/packs", "/admin/forum", "/admin/roles", "存储与备份", "业务设置", "feedback.enabled", "管理")
	if strings.Contains(dashboard, "暂时无法读取") {
		t.Error("admin panel failed to load")
	}
}
