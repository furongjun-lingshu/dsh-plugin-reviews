package site

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/core"
	"review/internal/forum"
)

func TestForumHTML(t *testing.T) {
	app := core.TestApp(t)
	forum.Register(app)
	site, err := New(app)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := app.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	now := core.Now()
	for _, user := range []string{"alice", "bob", "admin"} {
		role := "user"
		if user == "admin" {
			role = "admin"
		}
		exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',?,?)`, user, user, role, now, now)
		exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,0,?,?,0,0)`, user, user, core.Digest(user), now+600000, now+600000)
	}
	get := func(path, user string, code int, contains ...string) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if user != "" {
			req.AddCookie(&http.Cookie{Name: app.CookieName(), Value: user})
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != code {
			t.Fatalf("%s as %q returned %d, wanted %d: %s", path, user, rec.Code, code, body)
		}
		if rec.Code == http.StatusSeeOther {
			loc, err := rec.Result().Location()
			if err != nil || loc.Path != "/onboarding" || loc.Query().Get("returnTo") != path {
				t.Fatalf("bad return path %q: %v", rec.Header().Get("Location"), err)
			}
		}
		for _, text := range contains {
			if !strings.Contains(body, text) {
				t.Fatalf("%s missing %q: %s", path, text, body)
			}
		}
		return body
	}
	get("/forum", "", 200, "forum-board-card", "综合讨论", site.Prefix+"forum.js")
	get("/forum/new?board=general", "", 303)
	get("/forum/applications", "", 303)
	get("/forum/edit/topic", "", 303)
	get("/forum/general", "", 200, "登录后发帖", "这个分区还没有帖子。")
	get("/forum/announcements", "alice", 200, "该分区仅管理员可发帖。")
	get("/forum/new?draft=unknown", "alice", 200, "存草稿")
	exec(`INSERT INTO forum_post_drafts(id,author_id,board_id,title,body_md,created_at,updated_at) SELECT 'draft','alice',id,'私有','草稿正文',?,? FROM forum_boards WHERE slug='general'`, now, now)
	get("/forum/new?draft=draft", "alice", 200, "更新草稿", "草稿正文")
	if strings.Contains(get("/forum/new?draft=draft", "bob", 200, "存草稿"), "草稿正文") {
		t.Fatal("draft disclosed")
	}
	exec(`INSERT INTO forum_posts(id,board_id,author_id,title,body_md,created_at,updated_at) SELECT 'topic',id,'alice','讨论主题','**首帖**',?,? FROM forum_boards WHERE slug='general'`, now, now)
	exec(`INSERT INTO forum_post_replies(id,post_id,author_id,body_md,created_at,updated_at) VALUES('root','topic','bob','讨论回复',?,?)`, now, now)
	get("/forum/general?sort=last_reply", "alice", 200, "讨论主题", "/forum/new?board=general")
	get("/forum/general/topic", "alice", 200, "<strong>首帖</strong>", "/forum/edit/topic", "reply-root", "data-forum-favorite", date(now))
	get("/forum/announcements/topic", "", 404)
	get("/forum/edit/topic", "alice", 200, "保存修改", "**首帖**")
	get("/forum/edit/topic", "bob", 404)
	exec(`UPDATE forum_posts SET review_state='pending_review'`)
	pending := get("/forum/general/topic", "bob", 200, "该帖正在审核中")
	if strings.Contains(pending, "讨论主题") || strings.Contains(pending, "首帖") || strings.Contains(pending, "data-forum-favorite") {
		t.Fatal("pending post leaked")
	}
	exec(`INSERT INTO forum_board_applications(id,applicant_id,name,slug,reason,created_at) VALUES('a','alice','新分区','example','申请说明',?)`, now)
	get("/forum/applications", "alice", 200, "新分区", "待审核")
	get("/admin/forum", "admin", 200, "申请说明", `data-forum-form="review"`)
	get("/admin/forum?status=approved", "admin", 200, "没有已通过的申请。")
	get("/admin/forum", "alice", 403)
	exec(`INSERT INTO configuration_revisions(id,revision_number,definition_version,effective_snapshot,changes,reason,created_at) VALUES('cfg',999,1,'{}','[]','test',1)`)
	exec(`INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES('forum.enabled','false','cfg',1) ON CONFLICT(key) DO UPDATE SET value='false'`)
	for _, path := range []string{"/forum", "/forum/new", "/forum/general/topic", "/admin/forum"} {
		get(path, "admin", 404)
	}
}
