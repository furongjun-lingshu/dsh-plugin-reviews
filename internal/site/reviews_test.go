package site

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"review/internal/media"
	"strings"
	"testing"

	"review/internal/content"
	"review/internal/core"
	"review/internal/member"
	"review/internal/packs"
)

type reviewsFixture struct {
	t      *testing.T
	app    *core.App
	plugin string
}

func newReviewsFixture(t *testing.T) *reviewsFixture {
	t.Helper()
	a := core.TestApp(t)
	content.Register(a)
	member.Register(a)
	packs.Register(a)
	if _, e := New(a); e != nil {
		t.Fatal(e)
	}
	f := &reviewsFixture{t, a, core.ID()}
	for _, user := range []string{"alice", "other", "admin"} {
		role := "user"
		if user == "admin" {
			role = user
		}
		f.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, user, user, role)
		f.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, core.ID(), user, core.Digest(user), core.Now()+600000, core.Now()+600000)
	}
	f.exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,topics,created_at,updated_at) VALUES('repo','1','owner/name','https://example.org','["review-test-topic"]',1,1)`)
	f.exec(`INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES(?,'repo','dir',1,1)`, f.plugin)
	f.exec(`INSERT INTO plugin_categories(slug,label,topics,sort_order,is_visible,created_at,updated_at) VALUES('review-test','测试分类','["review-test-topic"]',1,1,1,1)`)
	return f
}
func (f *reviewsFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, e := f.app.DB.Exec(q, args...); e != nil {
		f.t.Fatal(q, e)
	}
}
func (f *reviewsFixture) request(user, method, path string, status int, data core.M) string {
	f.t.Helper()
	b, _ := json.Marshal(data)
	req := httptest.NewRequest(method, path, strings.NewReader(string(b)))
	if user != "" {
		req.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: user})
	}
	rec := httptest.NewRecorder()
	f.app.ServeHTTP(rec, req)
	if rec.Code != status {
		f.t.Fatalf("%s as %s: %d want %d: %.500s", path, user, rec.Code, status, rec.Body.String())
	}
	return rec.Body.String()
}
func (f *reviewsFixture) get(user, path string, status int, text ...string) string {
	f.t.Helper()
	body := f.request(user, "GET", path, status, nil)
	for _, s := range text {
		if !strings.Contains(body, s) {
			f.t.Fatalf("%s missing %q: %.3500s", path, s, body)
		}
	}
	return body
}
func (f *reviewsFixture) call(method, path string, status int, data core.M) core.M {
	f.t.Helper()
	body := f.request("alice", method, path, status, data)
	var out struct{ Data core.M }
	if e := json.Unmarshal([]byte(body), &out); e != nil {
		f.t.Fatal(e)
	}
	return out.Data
}
func TestReviewsHTML(t *testing.T) {
	f := newReviewsFixture(t)
	f.get("", "/reviews", 200, "暂无公开评测", "reviews.js", "reviews.css")
	f.get("", "/reviews/missing", 404)
	f.exec(`BEGIN;INSERT INTO content_entities(id,content_type,author_id,review_id,created_at,public_updated_at) VALUES('public','review','alice','public',1,1700000000000);
 INSERT INTO reviews(id,plugin_id,source_kind) SELECT 'public',id,'community' FROM plugins;
 INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,assessment_level,verdict,evidence_refs,submitted_at)
 SELECT 'rev','public',1,id,'三字词搜索','**正文** <script>oops</script>','{"kind":"known","value":"1.2 (commit abc)"}','{"kind":"unknown"}','quick','helpful','[{"url":"https://example.org","note":"AB 对比"}]',1700000000000 FROM plugins;
 UPDATE reviews SET published_revision_id='rev' WHERE id='public';
 INSERT INTO review_search(review_id,title,body,plugin_name) VALUES('public','三字词搜索','正文','owner/name');COMMIT;`)
	for _, q := range []string{"正文", "三字词", "owner", "词", ""} {
		f.get("", "/reviews?cat=review-test&source=community&q="+url.QueryEscape(q), 200, "测试分类", "三字词搜索", "owner/name / dir", "插件 1.2", "共 1 篇公开评测")
	}
	for _, query := range []string{"cat=__none__", "source=site", "q=%25", "q=%22OR%22"} {
		f.get("", "/reviews?"+query, 200, "没有匹配的公开评测")
	}
	f.get("", "/reviews?page=2&q=owner", 200, "您输入的页面不存在", `href="/reviews?q=owner"`)
	anon := f.get("", "/reviews/public", 200, "修订历史", "当前公开修订", "版本与时间", "有帮助", "举报", "登录后可以发表评论", "<strong>正文</strong>", "快测", "真有用", "AB 对比", "插件 1.2 (commit abc)")
	for _, secret := range []string{"作者操作", "管理员操作", "<script>oops", "ZgotmplZ"} {
		if strings.Contains(anon, secret) {
			t.Fatalf("unexpected %q in public view", secret)
		}
	}
	f.call("POST", "/api/reviews/public/helpful", 200, core.M{})
	f.get("alice", "/reviews/public", 200, "作者操作", "撤回评测", "发表评论", `data-helpful aria-pressed="true"`, `class="count-value">1`)
	f.get("other", "/reviews/public", 200, `data-helpful aria-pressed="false"`, `class="count-value">1`)
	f.get("admin", "/reviews/public", 200, "管理员操作", "隐藏内容")
	f.exec(`UPDATE content_entities SET visibility_control_version=visibility_control_version+1,hidden_at=1,hidden_by='admin',hidden_reason='hidden' WHERE id='public'`)
	if strings.Contains(f.get("admin", "/reviews/public", 200, "这篇评测已被隐藏", "解除隐藏"), "三字词搜索") {
		t.Fatal("hidden body disclosed")
	}
	f.get("", "/reviews?q="+url.QueryEscape("三字词"), 200, "没有匹配的公开评测")
}
func TestReviewsPagination(t *testing.T) {
	f := newReviewsFixture(t)
	f.exec(`BEGIN;
 WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<21)
 INSERT INTO content_entities(id,content_type,author_id,review_id,created_at,public_updated_at) SELECT 'r'||i,'review','alice','r'||i,1,i FROM n;
 INSERT INTO reviews(id,plugin_id,source_kind) SELECT ce.id,p.id,'site' FROM content_entities ce,plugins p;
 INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,submitted_at)
 SELECT 'v'||id,id,1,plugin_id,'分页评测 '||id,'内容','{}','{}',1 FROM reviews;
 UPDATE reviews SET published_revision_id='v'||id;COMMIT;`)
	f.get("", "/reviews?source=site&cat=review-test", 200, "第 1 / 2 页", `href="/reviews?cat=review-test&amp;page=2&amp;source=site"`, "分页评测 r21", `name="source" value="site"`)
	html := f.get("", "/reviews?source=site&cat=review-test&page=2", 200, "第 2 / 2 页", "分页评测 r1", `href="/reviews?cat=review-test&amp;source=site"`)
	if strings.Contains(html, "分页评测 r21") {
		t.Fatal("first-page article repeated on page 2")
	}
}
func TestReviewsDraftHTML(t *testing.T) {
	f := newReviewsFixture(t)
	d := f.call("POST", "/api/drafts", 201, core.M{"requestKey": core.ID()})
	id := d["draftId"].(string)
	path := "/me/drafts/" + id
	f.get("", path, 303)
	f.get("other", path, 404)
	f.get("other", path+"/choose-plugin", 404)
	f.get("alice", path, 200, "编辑评测草稿", "这份草稿还没有对应的插件", "导入 Markdown", "插入图片", "设置封面", `data-autosave="5"`)
	media.Register(f.app)
	attachment := f.call("POST", "/api/drafts/"+id+"/attachments", 201, core.M{"originalFilename": "cover.png"})["attachmentId"].(string)
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("PUT", "/api/attachments/"+attachment+"/file?usage=cover&draftId="+id, &buf)
	req.Header.Set("Content-Type", "image/png")
	req.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: "alice"})
	rec := httptest.NewRecorder()
	f.app.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("cover upload: %d %s", rec.Code, rec.Body.String())
	}
	f.get("alice", path, 200, "更换封面", "/media/"+attachment+"/DISPLAY")
	f.get("alice", path+"/choose-plugin?q=owner", 200, "owner/name / dir", `data-pick="`+f.plugin+`"`)
	f.get("alice", path+"/choose-plugin?q=none", 200, "没有匹配的插件")
	f.call("POST", "/api/drafts/plugin", 200, core.M{"draftId": id, "pluginId": f.plugin})
	f.get("alice", path+"/choose-plugin", 200, "当前已选", "换一个插件会替换这条关联")
	value := core.M{"draftId": id, "pluginId": f.plugin, "title": "测试稿", "expectedVersion": 0, "requestKey": core.ID(), "verdict": "helpful", "assessmentLevel": "deep", "pluginVersion": core.M{"kind": "known", "value": "v2"}, "body": []core.M{{"key": "p0", "markdown": "第一段"}, {"key": "p1", "markdown": "</textarea>"}}, "evidenceRefs": []core.M{{"url": "https://example.org", "note": "对照"}}}
	saved := f.call("PUT", "/api/drafts", 200, value)
	f.get("alice", path, 200, "更换插件", "owner/name / dir", "第一段\n\n&lt;/textarea&gt;", "https://example.org | 对照", `value="deep" checked`, `value="v2"`, `data-version="1"`)
	value["requestKey"], value["bodyMarkdown"], value["expectedSaveVersion"] = core.ID(), "草稿正文", saved["saveVersion"]
	sub := f.call("PATCH", "/api/drafts", 202, value)
	var linked string
	if e := f.app.DB.QueryRow(`SELECT f.attachment_id FROM review_revision_attachment_links l JOIN attachment_files f ON f.id=l.file_id WHERE l.usage='cover' AND l.review_revision_id=?`, sub["reviewRevisionId"]).Scan(&linked); e != nil || linked != attachment {
		t.Fatalf("revision cover: %q, %v", linked, e)
	}
	f.get("alice", path, 404)
	if strings.Contains(f.get("", "/reviews/"+sub["reviewId"].(string), 200, "尚未发布"), "草稿正文") {
		t.Fatal("unpublished draft leaked")
	}
}
func TestReviewsPackHTML(t *testing.T) {
	f := newReviewsFixture(t)
	f.exec(`BEGIN;INSERT INTO plugin_packs(id,author_id,created_at) VALUES('pack','alice',1);
 INSERT INTO content_entities(id,content_type,author_id,pack_release_id,created_at) VALUES('rel','pack_release','alice','rel',1);
 INSERT INTO plugin_pack_releases(id,pack_id,release_number,title,purpose,body_markdown,dsh_version,submitted_at,review_status) VALUES('rel','pack',2,'实用工具包','用途','正文','{}',1,'published');COMMIT;`)
	result := f.call("POST", "/api/pack-releases/rel/reviews", 201, core.M{"title": "专属测评", "bodyMarkdown": "**整合包正文**", "dshVersion": core.M{"kind": "known", "value": "3.0"}, "assessmentLevel": "standard", "verdict": "undetermined", "evidenceRefs": `[{"url":"https://example.org","note":"整合包证据"}]`})
	path := "/reviews/" + result["reviewId"].(string)
	f.get("", "/reviews?tab=packs&q="+url.QueryEscape("专属"), 200, "专属测评", "实用工具包 · 第 2 版", path)
	f.get("", path, 200, "返回整合包", "/packs/pack?v=2", "<strong>整合包正文</strong>", "DSH 3.0", "标准测评", "还说不准", "整合包证据", "举报", "发表评论")
	f.exec(`UPDATE content_entities SET visibility_control_version=visibility_control_version+1,withdrawn_at=2,withdrawal_reason='withdraw' WHERE id='rel'`)
	f.get("", "/reviews?tab=packs", 200, "还没有整合包测评")
	f.get("", path, 404)
}
