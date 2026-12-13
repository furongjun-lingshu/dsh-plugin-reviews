package content

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/core"
)

type fixture struct {
	t      *testing.T
	a      *core.App
	plugin string
}

func setup(t *testing.T) *fixture {
	t.Helper()
	t.Setenv("DSH_REVIEW_CONTENT_SCREEN", "")
	f := &fixture{t, core.TestApp(t), core.ID()}
	Register(f.a)
	if len(f.a.Routes) != 22 {
		t.Fatalf("routes: %d", len(f.a.Routes))
	}
	for _, user := range []string{"author", "other", "admin"} {
		role := "user"
		if user == "admin" {
			role = user
		}
		f.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, user, user, role)
		f.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, core.ID(), user, core.Digest(user), core.Now()+3600000, core.Now()+7200000)
	}
	f.exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,created_at,updated_at) VALUES('repo','1','owner/name','https://example.invalid',1,1)`)
	f.exec(`INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES(?,'repo','dir',1,1)`, f.plugin)
	return f
}
func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, e := f.a.DB.Exec(q, args...); e != nil {
		f.t.Fatal(q, e)
	}
}
func (f *fixture) want(want, q string, args ...any) {
	f.t.Helper()
	var got string
	if e := f.a.DB.QueryRow(q, args...).Scan(&got); e != nil || got != want {
		f.t.Fatalf("%s: got %q want %q; %v", q, got, want, e)
	}
}
func (f *fixture) call(user, method, path string, body M, status int) M {
	f.t.Helper()
	r := httptest.NewRequest(method, "/api/"+path, strings.NewReader(encode(body)))
	if user != "" {
		r.AddCookie(&http.Cookie{Name: f.a.CookieName(), Value: user})
	}
	w := httptest.NewRecorder()
	f.a.ServeHTTP(w, r)
	var reply M
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || w.Code != status || reply["ok"] != (status < 400) {
		f.t.Fatalf("%s %s as %q got %d want %d %s: %v", method, path, user, w.Code, status, w.Body, err)
	}
	if status >= 400 {
		return reply["error"].(M)
	}
	return reply["data"].(M)
}
func (f *fixture) process(typ, sub, code string) {
	f.t.Helper()
	var id string
	if e := f.a.DB.QueryRow(`SELECT id FROM background_tasks WHERE task_type=? AND deduplication_key=?`, typ, typ+":"+sub).Scan(&id); e != nil {
		f.t.Fatal(typ, sub, e)
	}
	e := Process(f.a.DB, typ, id, sub)
	var domain *core.Error
	if code == "" && e != nil || code != "" && (!errors.As(e, &domain) || domain.Code != code) {
		f.t.Fatalf("%s(%s) %v want %q", typ, sub, e, code)
	}
}

const longBody = "这是一段用于验证评测审核、快照和发布功能的正文，应当正常通过基础筛查。"

func submissionBody(id string) M {
	return M{"draftId": id, "requestKey": core.ID(), "expectedSaveVersion": 0, "title": "测试标题", "bodyMarkdown": longBody, "verdict": "helpful", "assessmentLevel": "standard", "evidenceRefs": []M{{"url": " https://example.invalid/test?q=1&b=2 ", "note": " "}}}
}
func (f *fixture) submit() M {
	f.t.Helper()
	d := f.call("author", "POST", "drafts", M{"requestKey": core.ID(), "pluginId": f.plugin}, 201)
	return f.call("author", "PATCH", "drafts", submissionBody(text(d["draftId"])), 202)
}
func (f *fixture) published() string {
	f.t.Helper()
	f.t.Setenv("DSH_REVIEW_CONTENT_SCREEN", "basic")
	s := f.submit()
	sub := text(s["submissionId"])
	f.process("review_check", sub, "")
	f.process("review_publish", sub, "")
	return text(s["reviewId"])
}
func require(t *testing.T, m M, key string, value any) {
	t.Helper()
	if m[key] != value {
		t.Fatalf("%s: want %v got %+v", key, value, m)
	}
}
func items(m M) []any { return m["items"].([]any) }

func TestCanonicalDigest(t *testing.T) {
	const want = `{"body":"<&>\\u2028` + "\u2028" + `","contentEntityId":"x","replyToCommentId":null}`
	if got := encode(M{"contentEntityId": "x", "replyToCommentId": nil, "body": "<&>\\u2028\u2028"}); got != want {
		t.Fatalf("digest preimage %q, want %q", got, want)
	}
}
func TestConcurrentSaveAndCoverSnapshot(t *testing.T) {
	f := setup(t)
	d := f.call("author", "POST", "drafts", M{"requestKey": "new", "pluginId": f.plugin}, 201)
	id := text(d["draftId"])
	results := make(chan int, 2)
	for _, key := range []string{"tab1", "tab2"} {
		go func() {
			r := httptest.NewRequest("PUT", "/api/drafts", strings.NewReader(encode(M{"draftId": id, "requestKey": key, "expectedVersion": 0, "title": key})))
			r.AddCookie(&http.Cookie{Name: f.a.CookieName(), Value: "author"})
			w := httptest.NewRecorder()
			f.a.ServeHTTP(w, r)
			results <- w.Code
		}()
	}
	a, b := <-results, <-results
	if min(a, b) != 200 || max(a, b) != 409 {
		t.Fatal(a, b)
	}
	f.want("1", `SELECT count(*) FROM draft_save_receipts`)
	f.exec(`INSERT INTO attachments(id,uploaded_by,original_filename,created_at) VALUES('img','author','test.png',1)`)
	f.exec(`INSERT INTO attachment_files(id,attachment_id,variant_key,variant_role,mime_type,byte_size,width,height,content_hash,processing_state,created_at) VALUES('file','img','test','display','image/png',1,1,1,?,'ready',1)`, core.Digest("test"))
	f.exec(`INSERT INTO draft_attachment_links(draft_id,file_id,usage) VALUES(?,'file','cover')`, id)
	body := submissionBody(id)
	body["expectedSaveVersion"] = 1
	out := f.call("author", "PATCH", "drafts", body, 202)
	f.want("file", `SELECT file_id FROM review_revision_attachment_links WHERE review_revision_id=? AND usage='cover'`, out["reviewRevisionId"])
}

func TestFreshDraftSaveAndAtomicDelete(t *testing.T) {
	f := setup(t)
	f.call("", "POST", "drafts", M{}, 401)
	f.call("author", "POST", "drafts", M{"requestKey": "x", "pluginId": core.ID()}, 400)
	a := f.call("author", "POST", "drafts", M{"requestKey": "a"}, 201)
	id := text(a["draftId"])
	require(t, f.call("author", "POST", "drafts", M{"requestKey": "b"}, 201), "draftId", id)
	b := f.call("author", "POST", "drafts", M{"requestKey": "c", "fresh": true}, 201)
	if b["draftId"] == id || b["reviewId"] == a["reviewId"] {
		t.Fatal("fresh import reused draft", a, b)
	}
	path := "drafts?draftId=" + id
	f.call("other", "GET", path, nil, 403)
	f.call("other", "POST", "drafts/plugin", M{"draftId": id, "pluginId": f.plugin}, 403)
	req := M{"draftId": id, "title": "正文 <a> & 标题", "expectedVersion": 0, "requestKey": "save1", "pluginVersion": M{"kind": "known"}}
	f.call("author", "PUT", "drafts", req, 400)
	req["pluginVersion"] = M{"kind": "unknown"}
	req["body"] = []M{{"key": "p0", "markdown": "段落一"}}
	first := f.call("author", "PUT", "drafts", req, 200)
	require(t, first, "replayed", false)
	second := f.call("author", "PUT", "drafts", req, 200)
	require(t, second, "savedAt", first["savedAt"])
	require(t, second, "replayed", true)
	f.call("other", "PUT", "drafts", req, 403)
	req["title"] = "另一个标题"
	require(t, f.call("author", "PUT", "drafts", req, 409), "code", "request_key_reused")
	req["requestKey"] = "stale"
	require(t, f.call("author", "PUT", "drafts", req, 409), "code", "version_conflict")
	require(t, f.call("author", "POST", "drafts/plugin", M{"draftId": id, "pluginId": f.plugin}, 200), "pluginLabel", "owner/name / dir")
	d := f.call("author", "GET", path, nil, 200)
	require(t, d, "pluginId", f.plugin)
	require(t, d["payload"].(M), "pluginId", nil)
	require(t, d["payload"].(M), "title", "正文 <a> & 标题")
	require(t, f.call("author", "GET", "drafts?draftId="+text(b["draftId"]), nil, 200)["payload"].(M), "title", "")
	other := f.call("other", "POST", "drafts", M{"requestKey": "x"}, 201)
	f.call("author", "POST", "drafts/batch-delete", M{"draftIds": []any{id, other["draftId"]}}, 403)
	f.call("author", "GET", path, nil, 200)
	f.want("0", "SELECT count(*) FROM operation_records")
	require(t, f.call("author", "POST", "drafts/batch-delete", M{"draftIds": []any{id, id, b["draftId"]}}, 200), "deleted", float64(2))
	f.call("other", "DELETE", "drafts?draftId="+text(other["draftId"]), nil, 200)
	f.want("0", "SELECT count(*) FROM content_entities")
	f.want("3", "SELECT count(*) FROM operation_records WHERE action_type='draft.delete'")
}
func TestManualReviewAndVisibility(t *testing.T) {
	f := setup(t)
	d := f.call("author", "POST", "drafts", M{"requestKey": "new", "pluginId": f.plugin}, 201)
	id := text(d["draftId"])
	review := text(d["reviewId"])
	path := "reviews/" + review
	body := submissionBody(id)
	refs := body["evidenceRefs"]
	body["evidenceRefs"] = nil
	f.call("author", "PATCH", "drafts", body, 400)
	body["evidenceRefs"] = refs
	body["assessmentLevel"] = "wrong"
	f.call("author", "PATCH", "drafts", body, 400)
	body["assessmentLevel"] = "quick"
	body["expectedSaveVersion"] = 1
	f.call("author", "PATCH", "drafts", body, 409)
	body["expectedSaveVersion"] = 0
	f.call("other", "PATCH", "drafts", body, 403)
	s := f.call("author", "PATCH", "drafts", body, 202)
	sub := text(s["submissionId"])
	require(t, f.call("author", "PATCH", "drafts", body, 202), "submissionId", sub)
	body["verdict"] = "harmful"
	require(t, f.call("author", "PATCH", "drafts", body, 409), "code", "request_key_reused")
	f.call("author", "GET", "drafts?draftId="+id, nil, 404)
	f.call("author", "POST", "drafts/plugin", M{"draftId": id, "pluginId": f.plugin}, 404)
	f.call("", "GET", path, nil, 404)
	f.call("other", "GET", path+"/revisions", nil, 404)
	require(t, f.call("admin", "GET", path+"/revisions", nil, 200), "canReadBodies", true)
	f.process("review_check", sub, "")
	f.process("review_check", sub, "")
	f.want("fault", "SELECT result FROM content_moderation_records")
	f.want("0", "SELECT count(*) FROM background_tasks WHERE task_type='review_publish'")
	f.call("author", "GET", "admin/submissions", nil, 403)
	f.call("admin", "GET", "admin/submissions?state=nope", nil, 400)
	rows := items(f.call("admin", "GET", "admin/submissions", nil, 200))
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	require(t, rows[0].(M), "stateVersion", float64(2))
	dec := "admin/submissions/" + sub + "/decisions"
	approval := M{"decision": "approve", "reason": "人工审核", "requestKey": "manual", "expectedStateVersion": 2}
	f.call("author", "POST", dec, approval, 403)
	require(t, f.call("admin", "POST", dec, approval, 200), "publishQueued", true)
	f.call("admin", "POST", dec, approval, 409)
	f.want("1", "SELECT count(*) FROM notifications WHERE kind='moderation_result' AND recipient_id='author'")
	f.process("review_publish", sub, "")
	f.process("review_publish", sub, "")
	f.process("review_check", sub, "")
	f.want("1", "SELECT count(*) FROM operation_records WHERE action_type='review.publish'")
	f.want("1", "SELECT count(*) FROM review_search WHERE review_id=?", review)
	f.want("4", "SELECT state_version FROM content_submissions WHERE id=?", sub)
	require(t, f.call("", "GET", path, nil, 200), "bodyMarkdown", longBody)
	require(t, f.call("", "GET", "reviews", nil, 200), "total", float64(1))
	f.call("", "GET", "reviews?page_size=30", nil, 400)
	meta := f.call("", "GET", path+"/revisions", nil, 200)["revisions"].([]any)[0].(M)
	if _, ok := meta["bodyMarkdown"]; ok {
		t.Fatal(meta)
	}
	require(t, meta, "status", "current")
	require(t, f.call("other", "POST", path+"/helpful", nil, 200), "helpful", true)
	require(t, f.call("", "GET", path+"/helpful", nil, 200), "count", float64(1))
	require(t, f.call("other", "POST", path+"/helpful", nil, 200), "count", float64(0))
	vis := "admin/content/" + review + "/visibility"
	v := M{"action": "hide", "reason": "暂时隐藏", "expected_visibility_control_version": 0, "request_key": "hide"}
	f.call("other", "POST", vis, v, 403)
	require(t, f.call("admin", "POST", vis, v, 200), "publicly_visible", false)
	f.call("admin", "POST", vis, v, 409)
	f.call("", "GET", path, nil, 404)
	f.call("", "GET", "content/"+review+"/comments", nil, 404)
	f.call("other", "POST", path+"/helpful", nil, 404)
	v["action"] = "unhide"
	v["expected_visibility_control_version"] = 1
	v["request_key"] = "show"
	require(t, f.call("admin", "POST", vis, v, 200), "publicly_visible", true)
	withdraw := M{"requestKey": "w", "expectedControlVersion": 2}
	f.call("admin", "POST", path+"/withdraw", withdraw, 403)
	f.call("author", "POST", path+"/withdraw", withdraw, 200)
	f.call("author", "POST", path+"/withdraw", withdraw, 409)
	f.call("", "GET", path+"/revisions", nil, 404)
	require(t, f.call("author", "GET", path+"/revisions", nil, 200), "withdrawn", true)
}
