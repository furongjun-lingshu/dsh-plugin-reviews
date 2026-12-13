package catalog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"review/internal/core"
	"strings"
	"testing"
)

type testApp struct {
	*core.App
	t *testing.T
}

func setup(t *testing.T) *testApp {
	t.Helper()
	t.Setenv("DSH_REVIEW_CATALOG_OFFLINE", "1")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("DSH_REVIEW_DISCOVERY_DAILY", "1")
	a := &testApp{core.TestApp(t), t}
	Register(a.App)
	for _, role := range []string{"user", "admin"} {
		a.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, role, role, role)
		a.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, role, role, core.Digest(role), core.Now()+3600000, core.Now()+7200000)
	}
	return a
}
func (a *testApp) exec(q string, args ...any) {
	a.t.Helper()
	if _, e := a.DB.Exec(q, args...); e != nil {
		a.t.Fatal(e)
	}
}
func (a *testApp) check(q string, want int) {
	a.t.Helper()
	var n int
	if e := a.DB.QueryRow(q).Scan(&n); e != nil || n != want {
		a.t.Fatal(q, n, want, e)
	}
}
func (a *testApp) call(method, endpoint, role, body string, status int) M {
	a.t.Helper()
	r := httptest.NewRequest(method, "http://example.test/api/"+endpoint, strings.NewReader(body))
	if role != "" {
		r.AddCookie(&http.Cookie{Name: a.CookieName(), Value: role})
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	var out M
	if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil || status != w.Code || out["ok"] != (status < 400) {
		a.t.Fatalf("%s %s: got %d want %d: %s (%v)", method, endpoint, w.Code, status, w.Body, e)
	}
	if status >= 400 {
		return object(out["error"])
	}
	return object(out["data"])
}
func (a *testApp) seed() {
	a.exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,created_at,updated_at,topics,description) VALUES('repo','1','acme/test','url',1,1,'["unmapped","alien"]','fallback'),('plain','2','acme/empty','url',1,1,NULL,NULL);
 INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at,display_name) VALUES('p','repo','.',1,1,'test'),('p2','repo','pkg',1,5,'test_100%'),('p3','plain','.',1,8,'third');`)
}
func TestGuards(t *testing.T) {
	a := setup(t)
	if len(a.Routes) != 13 {
		t.Fatal(a.Routes)
	}
	for k, access := range a.Routes {
		method, p, _ := strings.Cut(k, " /api/")
		if access != core.Public {
			a.call(method, p, "", "bad", 401)
		}
		if strings.HasPrefix(p, "admin/") {
			a.call(method, p, "user", "bad", 403)
		}
	}
	a.call("GET", "plugins?page_size=12", "", "", 400)
	a.call("GET", "plugins?page=0", "", "", 400)
	a.call("GET", "plugins/missing", "", "", 404)
	if m := a.call("GET", "plugins", "", "", 200); m["total"] != float64(0) || m["items"] == nil || m["page_size"] != float64(20) {
		t.Fatal(m)
	}
	a.call("POST", "plugins", "user", `{}`, 400)
	a.call("POST", "plugins", "user", `{"url":"https://github.com/user/repo","requestKey":"k"}`, 503)
	a.check(`SELECT points FROM rate_limiter_flexible WHERE key LIKE '%plugin_submission:user'`, 0)
}
func TestBrowseAndCategories(t *testing.T) {
	a := setup(t)
	a.seed()
	for _, raw := range []string{`{"slug":"__none__"}`, `{"slug":"valid","label":"x","topics":[]}`, `{"slug":"valid","label":"x","topics":["?"]}`, `{"slug":"valid","label":"x","topics":["topic"],"sortOrder":0.5}`} {
		a.call("POST", "admin/categories", "admin", raw, 400)
	}
	cat := object(a.call("POST", "admin/categories", "admin", `{"slug":" Mine ","label":"标记","topics":["alien","ALIEN"," unmapped "]}`, 201)["category"])
	if len(array(cat["topics"])) != 2 || cat["slug"] != "mine" {
		t.Fatal(cat)
	}
	a.call("POST", "admin/categories", "admin", `{"slug":"dup","label":"标记","topics":["alien"]}`, 400)
	cats, e := Categories(a.DB)
	if e != nil || len(cats) != 2 || cats[0]["repositoryCount"] != int64(1) || cats[0]["pluginCount"] != int64(2) || cats[1]["slug"] != "__none__" {
		t.Fatal(cats, e)
	}
	m := a.call("GET", "admin/categories", "admin", "", 200)
	if len(array(m["topics"])) != 2 || object(array(m["topics"])[0])["mapped"] != true {
		t.Fatal(m)
	}
	m = a.call("GET", "plugins/p", "", "", 200)
	if m["description"] != "fallback" || len(array(m["categories"])) != 1 || object(m["repository"])["githubRepositoryId"] != "1" {
		t.Fatal(m)
	}
	for q, n := range map[string]int{"cat=mine": 2, "cat=__none__": 1, "tag=__none__": 1, "tag=alien": 2, "q=%25": 1, "q=_": 1, "q=test": 2, "has_reviews=no": 3, "q=absent": 0} {
		page := a.call("GET", "plugins?"+q, "", "", 200)
		if page["total"] != float64(n) || len(array(page["items"])) != n {
			t.Fatal(q, page)
		}
	}
	m = a.call("GET", "plugins/search?q=test&limit=1", "", "", 200)
	if items := array(m["items"]); len(items) != 1 || object(items[0])["pluginId"] != "p" || len(object(items[0])) != 5 {
		t.Fatal(m)
	}
	page, e := List(a.DB, url.Values{"page": {"5"}, "page_size": {"1"}})
	if e != nil || page["total"] != 3 || len(page["items"].([]M)) != 0 {
		t.Fatal(page, e)
	}
	a.call("POST", "admin/categories", "admin", `{"slug":"mine","label":"标记","topics":["alien"],"isVisible":false}`, 201)
	cats, e = Categories(a.DB)
	if e != nil || len(cats) != 1 || cats[0]["slug"] != "__none__" {
		t.Fatal(cats, e)
	}
	a.call("DELETE", "admin/categories?slug=mine", "admin", "", 200)
	a.call("DELETE", "admin/categories?slug=mine", "admin", "", 404)
	a.check(`SELECT count(*) FROM operation_records WHERE actor_kind='admin'`, 4)
}
func TestAssessment(t *testing.T) {
	a := setup(t)
	a.seed()
	a.exec(`BEGIN; INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES ('v','review','user','v',1),('w','review','user','w',1),('x','review','user','x',1);
 INSERT INTO reviews(id,plugin_id,source_kind) VALUES('v','p','community'),('w','p','community'),('x','p2','community'); COMMIT;
 INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,assessment_level,submitted_at)
 SELECT id||'-rev',id,1,plugin_id,'Title','body','{}','{}',CASE id WHEN 'v' THEN 'quick' WHEN 'x' THEN 'deep' END,1 FROM reviews;
 UPDATE reviews SET published_revision_id=id||'-rev';`)
	m := a.call("GET", "plugins?sort=reviews&has_reviews=yes&assessment=quick&security=no", "", "", 200)
	items := array(m["items"])
	if len(items) != 1 || object(items[0])["securityAudit"] != nil || object(items[0])["publicReviewCount"] != float64(2) {
		t.Fatal(m)
	}
	m = a.call("GET", "plugins?assessment=standard&security=yes", "", "", 200)
	if m["total"] != float64(1) {
		t.Fatal(m)
	}
	a.exec(`UPDATE content_entities SET withdrawn_at=2,withdrawal_reason='test',visibility_control_version=visibility_control_version+1 WHERE id='v';UPDATE content_entities SET hidden_at=2,hidden_by='admin',hidden_reason='test',visibility_control_version=visibility_control_version+1 WHERE id='x'`)
	m = a.call("GET", "plugins?has_reviews=yes", "", "", 200)
	if m["total"] != float64(1) || object(array(m["items"])[0])["assessmentTier"] != "unlabelled" {
		t.Fatal(m)
	}
}
func TestCorrections(t *testing.T) {
	a := setup(t)
	a.seed()
	const endpoint = "plugins/p/corrections"
	for _, body := range []string{`{}`, `{"description":"x","proposed":{"forbidden":"abc"}}`, `{"description":"x","proposed":{}}`, `{"description":"x","proposed":{"display_name":"x"},"referenceUrl":"file:x"}`} {
		a.call("POST", endpoint, "user", body, 400)
	}
	body := `{"description":"why","proposed":{"description":"fixed","display_name":"新名称"},"referenceUrl":"https://example.test"}`
	id := text(a.call("POST", endpoint, "user", body, 201)["correctionId"])
	m := a.call("POST", endpoint, "user", body, 200)
	if m["created"] != false || m["correctionId"] != id {
		t.Fatal(m)
	}
	a.check(`SELECT points FROM rate_limiter_flexible WHERE key LIKE '%correction:user'`, 1)
	a.call("GET", "admin/corrections?state=invalid", "admin", "", 400)
	m = a.call("GET", "admin/corrections", "admin", "", 200)
	if len(array(m["corrections"])) != 1 {
		t.Fatal(m)
	}
	handle := "admin/corrections/" + id + "/handle"
	const approve = `{"action":"accept","reason":"yes"}`
	a.call("POST", handle, "admin", `{"action":"accept","reason":" "}`, 400)
	m = a.call("POST", handle, "admin", approve, 200)
	if m["state"] != "accepted" || m["notified"] != float64(1) {
		t.Fatal(m)
	}
	a.call("POST", handle, "admin", approve, 409)
	a.check(`SELECT count(*) FROM plugin_correction_handling_records`, 1)
	a.check(`SELECT count(*) FROM notifications WHERE kind='moderation_result' AND recipient_id='user'`, 1)
	if detail, e := Detail(a.DB, "p"); e != nil || detail["displayName"] != "新名称" || detail["description"] != "fixed" {
		t.Fatal(detail, e)
	}
	a.call("DELETE", "admin/plugins/p/overrides/invalid", "admin", "", 400)
	a.call("DELETE", "admin/plugins/p/overrides/display_name", "admin", "", 200)
	a.call("DELETE", "admin/plugins/p/overrides/display_name", "admin", "", 404)
	if detail, e := Detail(a.DB, "p"); e != nil || detail["displayName"] != "test" {
		t.Fatal(detail, e)
	}
	id = text(a.call("POST", endpoint, "admin", body, 201)["correctionId"])
	m = a.call("POST", "admin/corrections/"+id+"/handle", "admin", `{"action":"reject","reason":"no"}`, 200)
	if m["state"] != "rejected" || m["notified"] != float64(0) {
		t.Fatal(m)
	}
}
