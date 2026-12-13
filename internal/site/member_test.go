package site

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"review/internal/core"
	"review/internal/forum"
	"review/internal/member"
)

func TestMemberPages(t *testing.T) {
	a := core.TestApp(t)
	member.Register(a)
	forum.Register(a)
	s, err := New(a)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, params ...any) {
		t.Helper()
		if _, err := a.DB.Exec(q, params...); err != nil {
			t.Fatal(err)
		}
	}
	for _, user := range []string{"alice", "admin"} {
		role := "user"
		if user == "admin" {
			role = "admin"
		}
		exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, user, user+"<script>", role)
		exp := core.Now() + 3600000
		exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, user, user, core.Digest(user), exp, exp)
	}
	exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,created_at,updated_at) VALUES('repo','1','demo/pkg','https://example.invalid/pkg',1,1);
 INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES('p','repo','.',1,1);
 INSERT INTO favorite_folders(id,user_id,name,target_kind,is_default,created_at,updated_at) VALUES('f','alice','私人夹','plugin',1,1,1);
 INSERT INTO plugin_favorites(user_id,plugin_id,folder_id,created_at) VALUES('alice','p','f',1);
 INSERT INTO plugin_ownerships(id,plugin_id,user_id,source,status,claimed_note,created_at) VALUES('o','p','alice','claimed','pending','需要核实',1);
 INSERT INTO role_applications(id,user_id,role_type,status,evidence,note,created_at) VALUES('a','alice','developer','pending','{"verifiedPluginCount":1}','补充材料',1);
 INSERT INTO notifications(id,recipient_id,kind,actor_id,deduplication_key,detail,link_url,created_at) VALUES('n','alice','plugin_claim_result','admin','test','通知<script>','/me/my-plugins',1);
 BEGIN;INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES('review','review','alice','review',1);
 INSERT INTO reviews(id,plugin_id) VALUES('review','p');
 INSERT INTO content_drafts(id,owner_id,draft_type,review_id,payload,payload_schema_version,save_version,created_at,saved_at) VALUES('draft','alice','review','review','{"title":"100%<script>"}',3,0,1,1);COMMIT;`)
	get := func(user, path string, status int, expected ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("GET", path, nil)
		if user != "" {
			req.AddCookie(&http.Cookie{Name: a.CookieName(), Value: user})
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, req)
		body := w.Body.String()
		if w.Code != status {
			t.Fatalf("%s %s: %d instead of %d: %s", user, path, w.Code, status, body)
		}
		for _, part := range expected {
			if !strings.Contains(body, part) {
				t.Fatalf("%s missing %q in %s", path, part, body)
			}
		}
		for _, bad := range []string{"通知<script>", "alice<script>", "100%<script>", "<no value>", "#ZgotmplZ"} {
			if strings.Contains(body, bad) {
				t.Fatalf("%s: unsafe or invalid render %q", path, bad)
			}
		}
		return w
	}
	get("", "/onboarding", 200, "需要先登录")
	get("", "/me/settings", 303)
	get("alice", "/onboarding?returnTo=%2F%2Fexample.invalid", 200, `data-return="/"`)
	get("alice", "/me?q=%25", 200, "100%&lt;script&gt;", "/me/drafts/draft", s.Prefix+"member.js")
	if strings.Contains(get("admin", "/me", 200, "暂无草稿").Body.String(), "/me/drafts/draft") {
		t.Fatal("other user's draft visible")
	}
	get("alice", "/me?tab=submissions", 200, "暂无提交记录")
	get("alice", "/me?tab=published", 200, "暂无已发布评测")
	redirect := get("alice", "/me/favorites?q=demo%20pkg", 307)
	dest, err := url.Parse(redirect.Header().Get("Location"))
	if err != nil || dest.Path != "/me/favorites/plugins" || dest.Query().Get("q") != "demo pkg" {
		t.Fatal("lost search query")
	}
	get("alice", "/me/favorites/plugins", 200, "私人夹", "/me/favorites/f")
	get("alice", "/me/favorites/plugins?q=demo", 200, "demo/pkg")
	get("alice", "/me/favorites/f", 200, `data-member="batch"`, "/plugins/p?from=f")
	get("admin", "/me/favorites/f", 404)
	get("alice", "/me/favorites/packs", 200, "还没有收藏整合包")
	get("alice", "/me/favorites/posts", 200, "还没有收藏帖子")
	get("alice", "/me/my-plugins", 200, "审核中", "demo/pkg")
	get("alice", "/me/notifications", 200, "通知&lt;script&gt;", `data-id="n"`)
	get("alice", "/me/settings", 200, `data-member="withdraw"`, "alice&lt;script&gt;", "自动保存间隔")
	get("alice", "/me/posts", 200, "还没有发布帖子")
	get("alice", "/me/posts?tab=drafts", 200, "没有草稿")
	get("alice", "/admin/roles", 403)
	get("alice", "/admin/plugins/ownerships", 403)
	get("admin", "/admin/roles", 200, "补充材料", `value="approve"`)
	get("admin", "/admin/plugins/ownerships", 200, "需要核实", `value="verify"`)
}
