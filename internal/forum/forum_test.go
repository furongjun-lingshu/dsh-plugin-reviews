package forum

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/core"
)

type fixture struct {
	t   *testing.T
	app *core.App
}

func (f fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.app.DB.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}
func (f fixture) count(want int, q string, args ...any) {
	f.t.Helper()
	var n int
	if err := f.app.DB.QueryRow(q, args...).Scan(&n); err != nil || n != want {
		f.t.Fatalf("%s: got %d, err %v, want %d", q, n, err, want)
	}
}
func (f fixture) setting(key, value string) {
	f.exec(`INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES(?,?,'config',1) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
}
func setup(t *testing.T) fixture {
	t.Helper()
	f := fixture{t, core.TestApp(t)}
	Register(f.app)
	for _, user := range []string{"alice", "bob", "mod", "admin"} {
		role := "user"
		if user == "admin" {
			role = user
		}
		f.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',0,0)`, user, user, role)
		expires := core.Now() + 3600000
		f.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,0,?,?,0,0)`, user, user, core.Digest(user), expires, expires)
	}
	f.exec(`INSERT INTO configuration_revisions(id,revision_number,definition_version,effective_snapshot,changes,reason,created_at) VALUES('config',999,1,'{}','[]','testing',1)`)
	return f
}
func (f fixture) call(want int, user, method, path string, body M) M {
	f.t.Helper()
	payload, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: user})
	}
	rr := httptest.NewRecorder()
	f.app.ServeHTTP(rr, req)
	var res struct {
		OK    bool   `json:"ok"`
		Data  M      `json:"data"`
		ID    string `json:"request_id"`
		Error M      `json:"error"`
	}
	if err = json.Unmarshal(rr.Body.Bytes(), &res); err != nil || rr.Code != want || res.ID == "" || res.OK != (want < 400) {
		f.t.Fatalf("%s %s as %s: wanted %d got %d %s (%v)", method, path, user, want, rr.Code, rr.Body.String(), err)
	}
	if want >= 400 {
		return res.Error
	}
	return res.Data
}
func (f fixture) post(user, title string) string {
	f.t.Helper()
	return f.call(201, user, "POST", "/api/forum/posts", M{"boardSlug": "general", "title": title, "bodyMd": "**正文** [文档](/docs)"})["postId"].(string)
}
func (f fixture) board() string {
	f.t.Helper()
	return f.call(200, "alice", "GET", "/api/forum/boards/general", nil)["boardId"].(string)
}
func (f fixture) manage(status int, actor, board, action string, body M) {
	f.t.Helper()
	body["action"] = action
	f.call(status, actor, "POST", "/api/admin/forum/boards/"+board, body)
}
func check(t *testing.T, m M, key string, want any) {
	t.Helper()
	v, ok := m[key]
	if !ok || v != want {
		t.Fatalf("%s: expected %#v, got %#v (present=%v) in %v", key, want, v, ok, m)
	}
}
func first(m M) M { return m["items"].([]any)[0].(M) }

func TestBoardsAndGuards(t *testing.T) {
	f := setup(t)
	for range 2 {
		boards := f.call(200, "", "GET", "/api/forum/boards", nil)
		if len(boards["items"].([]any)) != 2 {
			t.Fatal(boards)
		}
		check(t, first(boards), "slug", "announcements")
		check(t, first(boards), "canPost", false)
	}
	f.call(401, "", "POST", "/api/forum/posts", M{})
	id := f.board()
	announce := f.call(200, "admin", "GET", "/api/forum/boards/announcements", nil)
	check(t, announce, "canPost", true)
	official := announce["boardId"].(string)
	f.manage(400, "admin", official, "set_status", M{"status": "archived"})
	f.manage(400, "admin", official, "set_posting_policy", M{"policy": "everyone"})
	f.manage(200, "admin", id, "transfer_owner", M{"userId": "alice"})
	f.manage(403, "alice", official, "appoint_moderator", M{"userId": "mod"})
	f.manage(200, "alice", id, "appoint_moderator", M{"userId": "mod"})
	f.manage(403, "mod", id, "remove_moderator", M{"userId": "alice"})
	f.manage(400, "alice", id, "remove_moderator", M{"userId": "alice"})
	f.call(403, "bob", "GET", "/api/admin/forum/boards/"+id, nil)
	members := f.call(200, "mod", "GET", "/api/admin/forum/boards/"+id, nil)
	check(t, members, "myRole", "moderator")
	if len(members["members"].([]any)) != 2 {
		t.Fatal(members)
	}
	f.manage(200, "alice", id, "set_posting_policy", M{"policy": "whitelist"})
	check(t, f.call(200, "bob", "GET", "/api/forum/boards/general", nil), "canPost", false)
	f.manage(200, "alice", id, "set_posting_rule", M{"userId": "bob", "mode": "allow"})
	post := f.post("bob", "白名单")
	f.manage(200, "alice", id, "set_posting_rule", M{"userId": "bob", "mode": "deny"})
	f.call(403, "bob", "POST", "/api/forum/posts/"+post+"/replies", M{"bodyMd": "禁止回复"})
	f.manage(200, "alice", id, "set_posting_rule", M{"userId": "bob", "mode": nil})
	f.manage(403, "alice", id, "set_status", M{"status": "archived"})
	f.manage(200, "admin", id, "set_status", M{"status": "archived"})
	f.call(403, "admin", "POST", "/api/forum/posts", M{"boardSlug": "general", "title": "归档", "bodyMd": "归档"})
	f.manage(200, "admin", id, "remove_moderator", M{"userId": "alice"})
	check(t, f.call(200, "", "GET", "/api/forum/boards/general", nil), "ownerId", nil)
	f.manage(200, "admin", id, "transfer_owner", M{"userId": "alice"})
	f.manage(200, "admin", id, "transfer_owner", M{"userId": "mod"})
	check(t, f.call(200, "alice", "GET", "/api/admin/forum/boards/"+id, nil), "myRole", "moderator")
	f.setting("forum.enabled", "false")
	for _, path := range []string{"/api/forum/boards", "/api/forum/drafts", "/api/admin/forum/applications", "/api/me/forum-posts"} {
		f.call(404, "", "GET", path, nil)
	}
}

func TestApplications(t *testing.T) {
	f := setup(t)
	const path = "/api/forum/applications"
	const admin = "/api/admin/forum/applications"
	body := M{"slug": " New-Zone ", "name": "专区", "reason": "需要独立讨论"}
	firstID := f.call(201, "alice", "POST", path, body)["applicationId"].(string)
	f.call(400, "bob", "POST", path, body)
	f.call(403, "bob", "GET", admin, nil)
	queue := f.call(200, "admin", "GET", admin, nil)
	check(t, queue, "total", float64(1))
	check(t, first(queue), "slug", "new-zone")
	f.call(400, "admin", "POST", admin+"/"+firstID, M{"action": "reject"})
	f.call(200, "admin", "POST", admin+"/"+firstID, M{"action": "reject", "note": "补充说明"})
	secondID := f.call(201, "alice", "POST", path, body)["applicationId"].(string)
	approve := M{"action": "approve"}
	id := f.call(200, "admin", "POST", admin+"/"+secondID, approve)["boardId"].(string)
	f.call(400, "admin", "POST", admin+"/"+secondID, approve)
	f.call(400, "bob", "POST", path, body)
	check(t, f.call(200, "alice", "GET", "/api/admin/forum/boards/"+id, nil), "myRole", "owner")
	check(t, first(f.call(200, "alice", "GET", path, nil)), "status", "approved")
	f.count(2, `SELECT count(*) FROM notifications WHERE kind='forum_board_application' AND recipient_id='alice'`)
}

func TestConcurrentSeedAndPublish(t *testing.T) {
	f := setup(t)
	parallel := func(n int, method, path string) map[int]int {
		start := make(chan struct{})
		codes := make(chan int, n)
		for range n {
			go func() {
				req := httptest.NewRequest(method, path, nil)
				req.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: "alice"})
				rr := httptest.NewRecorder()
				<-start
				f.app.ServeHTTP(rr, req)
				codes <- rr.Code
			}()
		}
		close(start)
		counts := map[int]int{}
		for range n {
			counts[<-codes]++
		}
		return counts
	}
	if codes := parallel(8, "GET", "/api/forum/boards"); codes[200] != 8 {
		t.Fatal(codes)
	}
	f.count(2, `SELECT COUNT(*) FROM forum_boards`)
	draft := f.call(201, "alice", "POST", "/api/forum/drafts", M{"boardId": f.board(), "title": "并发发布", "bodyMd": "只有一次"})
	if codes := parallel(4, "POST", "/api/forum/drafts/"+draft["draftId"].(string)); codes[201] != 1 || codes[400] != 3 {
		t.Fatal(codes)
	}
	f.count(1, `SELECT COUNT(*) FROM forum_posts`)
	f.count(1, `SELECT points FROM rate_limiter_flexible WHERE key='rlflx:forum_post:alice'`)
}

func TestAttachmentLimits(t *testing.T) {
	f := setup(t)
	f.setting("media.max_images_per_review", "1")
	for i := 0; i < 6; i++ {
		status := 201
		if i == 5 {
			status = 400
		}
		f.call(status, "alice", "POST", "/api/forum/attachments", M{"originalFilename": "test.png"})
	}
	f.exec(`UPDATE attachments SET processing_state='failed',last_error_code='invalid'`)
	f.setting("media.max_images_per_review", "9")
	ids := []string{}
	for range 10 {
		id := f.call(201, "alice", "POST", "/api/forum/attachments", M{"originalFilename": "test.png"})["attachmentId"].(string)
		ids = append(ids, id)
		f.exec(`UPDATE attachments SET processing_state='ready',ready_at=? WHERE id=?`, core.Now(), id)
		f.exec(`INSERT INTO attachment_files(id,attachment_id,variant_key,variant_role,mime_type,byte_size,width,height,content_hash,processing_state,created_at) VALUES(?,?,'display','display','image/png',1,1,1,?,'ready',1)`, core.ID(), id, strings.Repeat("a", 64))
	}
	body := M{"boardSlug": "general", "title": "图片", "bodyMd": "正文", "fileIds": ids}
	f.call(400, "alice", "POST", "/api/forum/posts", body)
	f.count(0, `SELECT COUNT(*) FROM forum_posts`)
	body["fileIds"] = ids[:9]
	post := f.call(201, "alice", "POST", "/api/forum/posts", body)
	f.count(9, `SELECT COUNT(*) FROM forum_post_attachment_links`)
	replies := "/api/forum/posts/" + post["postId"].(string) + "/replies"
	f.call(403, "bob", "POST", replies, body)
	f.call(201, "alice", "POST", replies, body)
	f.count(9, `SELECT COUNT(*) FROM forum_reply_attachment_links`)
}

func TestScreen(t *testing.T) {
	for _, c := range []struct{ title, text, words, want string }{
		{"正常", "www.a www.b www.c ![](https://d)", "", ""}, {"", "", "", "empty_content"},
		{"外链", "www.a www.b www.c https://d", "", "excessive_links"}, {"标题", "菠菜", "", "banned_word"},
		{"标题", "加微信", "custom", ""}, {"标题", "CuSTom", "custom", "banned_word"}, {"HELLO OK", "内容", "", "all_caps_title"},
		{"中文 HELLO", "内容", "", ""}, {"重复", strings.Repeat("啊", 16), "", "repeated_chars"},
	} {
		t.Run(c.title+"-"+c.want, func(t *testing.T) {
			rule, detail := screen(c.title, c.text, c.words)
			if rule != c.want || (rule == "") != (detail == "") {
				t.Fatalf("got %s %s", rule, detail)
			}
		})
	}
}
