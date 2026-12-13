package community

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/core"
)

type fixture struct {
	*testing.T
	*core.App
}

func setup(t *testing.T) fixture {
	t.Helper()
	f := fixture{t, core.TestApp(t)}
	Register(f.App)
	for _, id := range []string{"admin", "alice", "bob"} {
		role := "user"
		if id == "admin" {
			role = "admin"
		}
		f.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, id, id, role)
		until := core.Now() + 3600000
		f.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, id, id, core.Digest(id), until, until)
	}
	return f
}
func (f fixture) exec(sql string, args ...any) {
	f.Helper()
	if _, e := f.DB.Exec(sql, args...); e != nil {
		f.Fatal(sql, e)
	}
}
func (f fixture) check(sql string, want any) {
	f.Helper()
	var got any
	if e := f.DB.QueryRow(sql).Scan(&got); e != nil || got != want {
		f.Fatalf("%s: got %v, want %v (%v)", sql, got, want, e)
	}
}
func (f fixture) call(user, method, path, body string, status int) M {
	f.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if user != "" {
		r.AddCookie(&http.Cookie{Name: f.CookieName(), Value: user})
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	var resp M
	if e := json.Unmarshal(w.Body.Bytes(), &resp); e != nil || w.Code != status || resp["ok"] != (status < 400) || resp["request_id"] == nil {
		f.Fatalf("%s %s as %s: expected %d, got %d %s", method, path, user, status, w.Code, w.Body)
	}
	if status >= 400 {
		return resp["error"].(M)
	}
	return resp["data"].(M)
}
func TestAccess(t *testing.T) {
	f := setup(t)
	if len(f.Routes) != 25 {
		t.Fatal(len(f.Routes))
	}
	for pattern, access := range f.Routes {
		method, path, _ := strings.Cut(pattern, " ")
		if access != core.Public {
			f.call("", method, path, "not JSON", 401)
		}
		if strings.HasPrefix(path, "/api/admin/") {
			f.call("alice", method, path, "not JSON", 403)
		}
	}
}

const pluginSeed = `INSERT INTO repositories(id,github_repository_id,full_name,html_url,is_archived,created_at,updated_at) VALUES('repo','1','demo/test','https://example.invalid',1,1,1);INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES('plug','repo','.',1,1);`

func TestFeatured(t *testing.T) {
	f := setup(t)
	f.exec(pluginSeed)
	const admin = "/api/admin/featured"
	const sub = "/api/featured/subscription"
	if f.call("", "GET", sub, "", 200)["subscribed"] != false {
		t.Fatal("guest subscribed")
	}
	f.call("alice", "POST", sub, "", 200)
	f.call("alice", "POST", sub, "", 200)
	for range 2 {
		if f.call("admin", "POST", admin, `{"title":"一期","theme":"主题","requestKey":"new"}`, 201)["issueNumber"] != 1.0 {
			t.Fatal("duplicate draft")
		}
	}
	f.call("admin", "GET", admin, "", 200)
	f.call("admin", "GET", admin+"/1", "", 200)
	f.call("alice", "GET", "/api/featured/1", "", 404)
	f.call("admin", "POST", admin+"/1/publish", `{"expectedVersion":0}`, 400)
	const item = `{"pluginId":"plug","summary":"foo","reason":"bar","score":97}`
	const update = `{"title":"更新","theme":"主题","prefaceMd":"前言","expectedVersion":0,"items":[` + item + `]}`
	f.call("admin", "PATCH", admin+"/1", update, 200)
	f.call("admin", "PATCH", admin+"/1", update, 409)
	bad := strings.Replace(strings.Replace(update, ":0,", ":1,", 1), item, item+","+item, 1)
	err := f.call("admin", "PATCH", admin+"/1", bad, 400)
	if err["fields"].([]any)[0].(M)["path"] != "items[1].pluginId" {
		t.Fatal(err)
	}
	f.check(`SELECT count(*) FROM featured_column_items`, int64(1))
	f.exec(`CREATE TRIGGER stop_notice BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT,'test rollback'); END;`)
	f.call("admin", "POST", admin+"/1/publish", `{"expectedVersion":1}`, 500)
	f.check(`SELECT status FROM featured_columns`, "draft")
	f.check(`SELECT count(*) FROM operation_records WHERE action_type='featured.publish'`, int64(0))
	f.exec(`DROP TRIGGER stop_notice`)
	if f.call("admin", "POST", admin+"/1/publish", `{"expectedVersion":1}`, 200)["notified"] != 1.0 {
		t.Fatal("notification missing")
	}
	f.check(`SELECT link_url FROM notifications WHERE kind='featured_published' AND recipient_id='alice'`, "/featured/1")
	f.call("admin", "POST", admin+"/1/publish", `{"expectedVersion":2}`, 409)
	f.call("admin", "DELETE", admin+"/1", "", 409)
	f.call("alice", "DELETE", sub, "", 200)
	list := f.call("", "GET", "/api/featured", "", 200)
	if list["total"] != 1.0 || list["page_size"] != 10.0 {
		t.Fatal(list)
	}
	detail := f.call("", "GET", "/api/featured/1", "", 200)
	if detail["items"].([]any)[0].(M)["plugin"].(M)["isArchived"] != true {
		t.Fatal(detail)
	}
	f.call("admin", "POST", admin, `{"title":"二期","theme":"主题","requestKey":"draft2"}`, 201)
	f.call("admin", "DELETE", admin+"/2", "", 200)
}
func TestFeedbackAndSettings(t *testing.T) {
	f := setup(t)
	const settings = "/api/admin/settings"
	const submit = "/api/feedback"
	const admin = "/api/admin/feedback"
	const change = `{"requestKey":"limit","reason":"test","changes":{"rate_limits.feedback_per_hour":2,"forum.banned_words":"甲乙"}}`
	f.call("admin", "PUT", settings, change, 200)
	if f.call("admin", "PUT", settings, change, 200)["revision_id"] != nil {
		t.Fatal("no-op revision")
	}
	f.call("admin", "PUT", settings, `{"requestKey":"bad","reason":"test","changes":{"feedback.enabled":false,"rate_limits.feedback_per_hour":0}}`, 400)
	model := f.call("admin", "GET", settings, "", 200)
	if len(model["definitions"].([]any)) != 23 || len(model["history"].([]any)) != 1 || model["effective"].(M)["feedback.enabled"] != true {
		t.Fatal(model)
	}
	const body = `{"kind":"bug","title":"Oops","body":"描述","pageUrl":"/plugins/p1?x=1","contextJson":"{}"}`
	f.call("alice", "POST", submit, strings.Replace(body, "/plugins/", "//", 1), 400)
	id := text(f.call("alice", "POST", submit, body, 201)["ticketId"])
	if f.call("alice", "POST", submit, body, 200)["ticketId"] != id {
		t.Fatal("dedupe failed")
	}
	f.check(`SELECT points FROM rate_limiter_flexible WHERE key='rlflx:feedback:alice'`, int64(1))
	other := text(f.call("alice", "POST", submit, strings.Replace(body, "p1", "p2", 1), 201)["ticketId"])
	err := f.call("alice", "POST", submit, body, 429)
	if err["context"].(M)["limit"] != 2.0 {
		t.Fatal(err)
	}
	f.call("bob", "GET", submit+"/"+id, "", 404)
	f.call("admin", "GET", submit+"/"+id, "", 404)
	mine := f.call("alice", "GET", submit+"/"+id, "", 200)
	if mine["objectId"] != "p1" || mine["contextJson"] != nil || mine["submittedBy"] != nil {
		t.Fatal(mine)
	}
	f.call("alice", "GET", submit, "", 200)
	ticket := f.call("admin", "GET", admin+"/"+id, "", 200)
	if ticket["contextJson"] != "{}" || ticket["submittedBy"].(M)["userId"] != "alice" {
		t.Fatal(ticket)
	}
	f.call("admin", "PUT", settings, `{"requestKey":"off","reason":"test","changes":{"feedback.enabled":false}}`, 200)
	f.call("alice", "GET", submit, "", 404)
	f.call("alice", "POST", submit, body, 404)
	handle := func(id, action, dup string, status int) M {
		return f.call("admin", "POST", admin+"/"+id+"/handle", `{"action":"`+action+`","duplicateOf":"`+dup+`","reason":"理由","replyText":"答复"}`, status)
	}
	handle(id, "duplicate", id, 400)
	handle(id, "duplicate", other, 200)
	handle(other, "duplicate", id, 400)
	handle(id, "fix", "", 409)
	handle(id, "reopen", "", 200)
	handle(id, "fix", "", 200)
	if f.call("admin", "GET", admin+"?status=fixed&kind=bug", "", 200)["total"] != 1.0 {
		t.Fatal("queue")
	}
	f.check(`SELECT count(*) FROM feedback_handling_records WHERE notified=1`, int64(3))
	f.check(`SELECT count(*) FROM notifications WHERE kind='feedback_result' AND detail='已修复：答复'`, int64(1))
}
func TestReports(t *testing.T) {
	f := setup(t)
	f.exec(`INSERT INTO forum_boards(id,slug,name,created_by,created_at,updated_at) VALUES('b','test','test','admin',1,1);
 INSERT INTO forum_posts(id,board_id,author_id,title,body_md,reply_count,created_at,updated_at) VALUES('p','b','bob','title','body',1,1,1);
 INSERT INTO forum_post_replies(id,post_id,author_id,body_md,created_at,updated_at) VALUES('reply','p','bob','answer',1,1);`)
	const submit = "/api/reports"
	const queue = "/api/admin/reports"
	const body = `{"targetKind":"forum_reply","targetId":"reply","reason":"spam"}`
	f.call("alice", "POST", submit, `{"targetKind":"review","targetId":"absent","reason":"other"}`, 404)
	id := text(f.call("alice", "POST", submit, body, 201)["reportId"])
	if f.call("alice", "POST", submit, body, 200)["reportId"] != id {
		t.Fatal("dedupe failed")
	}
	row := f.call("admin", "GET", queue, "", 200)["reports"].([]any)[0].(M)
	if row["targetHref"] != "/forum/test/p" || row["targetExcerpt"] != "回复：answer" {
		t.Fatal(row)
	}
	handle := queue + "/" + id + "/handle"
	const evidence = `{"action":"request_evidence","reason":"test"}`
	f.call("admin", "POST", handle, evidence, 200)
	if f.call("admin", "POST", handle, evidence, 200)["notified"] != 0.0 {
		t.Fatal("duplicate evidence notice")
	}
	if f.call("admin", "POST", handle, `{"action":"hide","reason":"违规"}`, 200)["notified"] != 2.0 {
		t.Fatal("notices")
	}
	f.call("admin", "POST", handle, evidence, 409)
	f.check(`SELECT reply_count FROM forum_posts`, int64(0))
	f.check(`SELECT status FROM forum_post_replies`, "deleted")
	f.call("alice", "POST", submit, body, 404)
	id = text(f.call("alice", "POST", submit, `{"targetKind":"post","targetId":"p","reason":"other"}`, 201)["reportId"])
	f.call("admin", "POST", queue+"/"+id+"/handle", `{"action":"dismiss","reason":"test"}`, 200)
	f.call("admin", "GET", queue+"?state=x", "", 400)
}
func TestContentReports(t *testing.T) {
	f := setup(t)
	f.exec(pluginSeed)
	f.exec(`BEGIN;
 INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES('review','review','bob','review',1);
 INSERT INTO reviews(id,plugin_id) VALUES('review','plug');
 INSERT INTO plugin_packs(id,author_id,created_at) VALUES('pack','bob',1);
 INSERT INTO content_entities(id,content_type,author_id,pack_release_id,created_at) VALUES('rel','pack_release','bob','rel',1);
 INSERT INTO plugin_pack_releases(id,pack_id,release_number,title,purpose,body_markdown,dsh_version,submitted_at,review_status) VALUES('rel','pack',1,'版本','用途','正文','{}',1,'published');COMMIT;`)
	const review = `{"targetKind":"review","targetId":"review","reason":"spam"}`
	f.call("alice", "POST", "/api/reports", review, 404)
	f.exec(`INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,submitted_at) VALUES('rev','review',1,'plug','标题','正文','{}','{}',1);
 UPDATE reviews SET published_revision_id='rev' WHERE id='review';
 INSERT INTO comments(id,content_entity_id,author_id,created_at) VALUES('c1','review','bob',1),('c2','review','bob',1);
 INSERT INTO comment_revisions(id,comment_id,revision_number,body,submitted_at) VALUES('v1','c1',1,'评论一',1),('v2','c2',1,'评论二',1);
 UPDATE comments SET published_revision_id='v1' WHERE id='c1'; UPDATE comments SET published_revision_id='v2' WHERE id='c2';`)
	for _, body := range []string{`{"targetKind":"comment","targetId":"c1","reason":"spam"}`, `{"targetKind":"comment","targetId":"c2","reason":"spam"}`, review, `{"targetKind":"pack_release","targetId":"rel","reason":"spam"}`} {
		f.call("alice", "POST", "/api/reports", body, 201)
	}
	const queue = "/api/admin/reports"
	rows := f.call("admin", "GET", queue, "", 200)["reports"].([]any)
	if len(rows) != 4 {
		t.Fatal(rows)
	}
	for _, raw := range rows {
		row := raw.(M)
		if row["targetKind"] == "pack_release" && row["targetHref"] != "/packs/pack?v=1" {
			t.Fatal(row)
		}
		f.call("admin", "POST", queue+"/"+text(row["reportId"])+"/handle", `{"action":"hide","reason":"违规"}`, 200)
	}
	f.check(`SELECT count(*) FROM comments WHERE hidden_by='admin'`, int64(2))
	f.check(`SELECT count(*) FROM content_entities WHERE hidden_by='admin' AND visibility_control_version=1`, int64(2))
	f.check(`SELECT count(*) FROM notifications WHERE kind='moderation_result' AND content_entity_id IS NOT NULL`, int64(8))
	f.call("alice", "POST", "/api/reports", review, 404)
}

func TestUsersAndOperations(t *testing.T) {
	f := setup(t)
	const users = "/api/admin/users"
	const ops = "/api/admin/operations"
	if f.call("admin", "GET", users, "", 200)["active_admin_count"] != 1.0 {
		t.Fatal("admin count")
	}
	const disable = `{"action":"set_status","request_key":"disable","reason":"test","account_status":"disabled","expected_account_status_version":0}`
	if f.call("admin", "PATCH", users+"/admin", disable, 403)["context"].(M)["guard"] != "last_active_admin" {
		t.Fatal("unguarded admin")
	}
	f.call("admin", "PATCH", users+"/alice", disable, 200)
	f.call("alice", "GET", "/api/feedback", "", 401)
	replay := f.call("admin", "PATCH", users+"/alice", disable, 200)
	if replay["replayed"] != true || replay["revoked_sessions"] != 1.0 {
		t.Fatal(replay)
	}
	if f.call("admin", "PATCH", users+"/bob", disable, 409)["code"] != "request_key_reused" {
		t.Fatal("request key")
	}
	const grant = `{"action":"set_role","request_key":"grant","role":"admin","expected_management_version":0}`
	f.call("admin", "PATCH", users+"/alice", grant, 403)
	f.call("admin", "PATCH", users+"/bob", grant, 200)
	f.call("admin", "PATCH", users+"/bob", strings.Replace(grant, "grant", "other", 1), 409)
	if f.call("bob", "GET", ops+"?action=identity.set_user_role&actor=admin", "", 200)["total"] != 1.0 {
		t.Fatal("filter")
	}
	f.call("bob", "GET", ops+"?view=decisions", "", 200)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<31) INSERT INTO operation_records(id,action_type,operation_key,actor_kind,target_type,target_id,target_snapshot,changes,reason,created_at) SELECT 'sys'||i,'system.test','k'||i,'system','user','alice','{}','{}','test',i FROM n`)
	second := f.call("admin", "GET", ops+"?actor=system&page=2", "", 200)
	if second["total"] != 31.0 || second["has_next"] != false || second["items"].([]any)[0].(M)["id"] != "sys1" {
		t.Fatal(second)
	}
}
