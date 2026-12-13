package member

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/core"
)

type fixture struct {
	t *testing.T
	a *core.App
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t, core.TestApp(t)}
	Register(f.a)
	for _, u := range []string{"alice", "bob", "admin"} {
		role := "user"
		if u == "admin" {
			role = "admin"
		}
		f.sql(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, u, u, role)
		exp := core.Now() + day
		f.sql(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, u, u, core.Digest(u), exp, exp)
	}
	f.sql(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,owner_login,created_at,updated_at) VALUES('repo','1','Alice/pkg','https://example.invalid/pkg','Alice',1,1);
 INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES('p','repo','.',1,1),('q','repo','q',1,1);
 INSERT INTO external_identities(id,user_id,provider,provider_user_id,provider_username,profile_url,created_at,synced_at) VALUES('ei','alice','github','1','ALICE','',1,1);`)
	return f
}
func (f *fixture) sql(q string, args ...any) {
	f.t.Helper()
	if _, err := f.a.DB.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) call(user, method, path, body string, status int) M {
	f.t.Helper()
	req := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if user != "" {
		req.AddCookie(&http.Cookie{Name: f.a.CookieName(), Value: user})
	}
	rec := httptest.NewRecorder()
	f.a.ServeHTTP(rec, req)
	var result M
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != status || result["ok"] != (status < 400) || result["request_id"] == nil {
		f.t.Fatalf("%s %s as %s: expected %d, got %d: %s", method, path, user, status, rec.Code, rec.Body.String())
	}
	if status >= 400 {
		return result["error"].(M)
	}
	return result["data"].(M)
}
func check(t *testing.T, got, want any) {
	t.Helper()
	if got != want {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}
func first(data M, key string) M { return data[key].([]any)[0].(M) }

func TestConcurrentApplicationReview(t *testing.T) {
	f := setup(t)
	bad := f.call("alice", "POST", applyPath, `{"roleType":"admin"}`, 400)
	check(t, first(bad, "fields")["path"], "roleType")
	f.call("alice", "POST", claimP, `{}`, 201)
	id := f.call("alice", "POST", applyPath, developer, 201)["id"].(string)
	start := make(chan struct{})
	codes := make(chan int, 2)
	for range 2 {
		go func() {
			req := httptest.NewRequest("POST", "/api/"+adminPath+"/"+id, strings.NewReader(`{"decision":"approve"}`))
			req.AddCookie(&http.Cookie{Name: f.a.CookieName(), Value: "admin"})
			rec := httptest.NewRecorder()
			<-start
			f.a.ServeHTTP(rec, req)
			codes <- rec.Code
		}()
	}
	close(start)
	a, b := <-codes, <-codes
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatalf("unexpected status pair: %d, %d", a, b)
	}
	check(t, f.call("alice", "GET", "me/notifications", "", 200)["unreadCount"], float64(1))
}

func TestPersonalSettingsAndAccess(t *testing.T) {
	f := setup(t)
	for _, path := range []string{"me/plugins", "me/roles", "me/favorites", "me/favorites/folders"} {
		check(t, f.call("", "GET", path, "", 200)["authenticated"], false)
	}
	f.call("", "GET", "me/notifications", "", 401)
	f.call("", "PATCH", "me/preferences", "bad json", 401)
	f.call("bob", "POST", "admin/role-applications/other", "bad json", 403)
	f.call("bob", "GET", "admin/plugin-ownerships", "", 403)
	f.call("alice", "PATCH", "me/profile", `{"nickname":"  "}`, 400)
	check(t, f.call("alice", "PATCH", "me/profile", `{"nickname":"  小雨  ","role":"admin"}`, 200)["nickname"], "小雨")
	var name string
	if err := f.a.DB.QueryRow(`SELECT nickname FROM users WHERE role='user' AND id='alice'`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	check(t, name, "小雨")
	f.call("alice", "PATCH", "me/preferences", `{"editorAutosaveSeconds":"5"}`, 400)
	f.call("alice", "PATCH", "me/preferences", `{"editorAutosaveSeconds":7}`, 400)
	f.call("alice", "PATCH", "me/preferences", `{"editorAutosaveSeconds":0}`, 200)
	check(t, f.call("alice", "GET", "me/preferences", "", 200)["editorAutosaveSeconds"], float64(0))
	check(t, f.call("bob", "GET", "me/preferences", "", 200)["editorAutosaveSeconds"], float64(5))
}

func TestFoldersAndAtomicBatch(t *testing.T) {
	f := setup(t)
	const fav = "me/favorites"
	const folders = fav + "/folders"
	f.call("", "GET", fav+"?kind=other", "", 400)
	f.call("alice", "POST", folders, `{"name":"`+strings.Repeat("😀", 21)+`"}`, 400)
	id := f.call("alice", "POST", folders, `{"name":" 收集 "}`, 201)["folderId"].(string)
	f.call("alice", "POST", folders, `{"name":"收集"}`, 400)
	postID := f.call("alice", "POST", folders, `{"name":"收集","kind":"post"}`, 201)["folderId"].(string)
	f.call("alice", "POST", fav, `{"pluginId":"p","folderId":"`+postID+`"}`, 400)
	f.call("bob", "POST", fav, `{"pluginId":"p","folderId":"`+id+`"}`, 400)
	f.call("bob", "DELETE", folders+"/"+id, "", 404)
	f.call("bob", "PATCH", folders+"/"+id, `{"name":"other"}`, 404)
	f.call("alice", "PATCH", folders+"/"+id, `{"name":"new"}`, 200)
	var def string
	for range 2 {
		def = f.call("alice", "POST", fav, `{"pluginId":"p"}`, 200)["folderId"].(string)
	}
	f.call("alice", "DELETE", folders+"/"+def, "", 400)
	f.call("alice", "POST", fav+"/batch", `{"action":"remove","pluginIds":["p","q"]}`, 400)
	check(t, f.call("alice", "POST", fav+"/batch", `{"action":"move","pluginIds":["p","p"],"folderId":"`+id+`"}`, 200)["affected"], float64(1))
	p := first(f.call("alice", "GET", fav+"?kind=pack", "", 200), "plugins")
	check(t, p["folderName"], "new")
	check(t, p["isArchived"], false)
	check(t, f.call("alice", "DELETE", folders+"/"+id, "", 200)["moved"], float64(1))
	check(t, first(f.call("alice", "GET", folders, "", 200), "folders")["isDefault"], true)
	check(t, first(f.call("alice", "GET", fav, "", 200), "plugins")["folderId"], def)
	f.call("alice", "DELETE", fav+"?pluginId=p", "", 200)
	check(t, len(f.call("alice", "GET", fav, "", 200)["plugins"].([]any)), 0)
}

func TestFavoriteVisibilityAndInbox(t *testing.T) {
	f := setup(t)
	f.sql(`INSERT INTO forum_boards(id,slug,name,created_by,created_at,updated_at) VALUES('b','demo','讨论','admin',1,1);
 INSERT INTO forum_posts(id,board_id,author_id,title,body_md,created_at,updated_at) VALUES('post','b','bob','主题','内容',1,1);
 INSERT INTO forum_post_replies(id,post_id,author_id,body_md,created_at,updated_at) VALUES('reply','post','alice','回复',1,1);
 INSERT INTO plugin_packs(id,author_id,created_at) VALUES('pack','bob',1);`)
	const fav = "me/favorites"
	const pack = `{"targetId":"pack","kind":"pack"}`
	const post = `{"targetId":"post","kind":"post"}`
	f.call("alice", "POST", fav, pack, 404)
	f.sql(`BEGIN;INSERT INTO content_entities(id,content_type,author_id,pack_release_id,created_at) VALUES('rel','pack_release','bob','rel',1);
 INSERT INTO plugin_pack_releases(id,pack_id,release_number,title,purpose,body_markdown,dsh_version,submitted_at,review_status) VALUES('rel','pack',1,'标题','用途','正文','{}',1,'published');COMMIT;`)
	f.call("alice", "POST", fav, pack, 200)
	check(t, first(f.call("alice", "GET", fav+"?kind=pack", "", 200), "items")["hasPublicRelease"], true)
	f.sql(`UPDATE content_entities SET withdrawn_at=2,withdrawal_reason='下架',visibility_control_version=visibility_control_version+1 WHERE id='rel'`)
	f.call("alice", "POST", fav, pack, 404)
	f.call("alice", "DELETE", fav+"?kind=pack&targetId=pack", "", 200)
	f.call("alice", "POST", fav, post, 200)
	f.sql(`UPDATE forum_posts SET status='deleted',deleted_by='admin',deleted_at=3 WHERE id='post'`)
	f.call("alice", "POST", fav, post, 404)
	check(t, first(f.call("alice", "GET", fav+"?kind=post", "", 200), "items")["status"], "deleted")
	f.call("alice", "DELETE", fav+"?kind=post&targetId=post", "", 200)
	f.sql(`INSERT INTO notifications(id,recipient_id,kind,actor_id,deduplication_key,detail,created_at,content_entity_id) VALUES
 ('n','bob','forum_reply','alice','forum_reply:reply:bob','回复',5,NULL),('m','bob','moderation_result','admin','m','审核',4,'rel')`)
	const inbox = "me/notifications"
	f.call("bob", "GET", inbox+"?limit=51", "", 400)
	data := f.call("bob", "GET", inbox+"?limit=1", "", 200)
	check(t, data["unreadCount"], float64(2))
	check(t, first(data, "items")["href"], "/forum/demo/post#reply-reply")
	check(t, f.call("alice", "POST", inbox+"/read", `{"ids":["n"]}`, 200)["marked"], float64(0))
	check(t, f.call("bob", "POST", inbox+"/read", `{"ids":["n",2,"n"]}`, 200)["marked"], float64(1))
	check(t, first(f.call("bob", "GET", inbox+"?unread_only=1", "", 200), "items")["href"], "/packs/pack?v=1")
	check(t, f.call("bob", "POST", inbox+"/read", `{"all":true}`, 200)["marked"], float64(1))
}
