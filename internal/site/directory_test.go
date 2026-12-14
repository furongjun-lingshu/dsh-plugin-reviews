package site

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/catalog"
	"review/internal/content"
	"review/internal/core"
	"review/internal/member"
	"review/internal/packs"
)

type directoryFixture struct {
	t   *testing.T
	app *core.App
}

func directoryTest(t *testing.T) directoryFixture {
	t.Helper()
	a := core.TestApp(t)
	t.Setenv("REVIEW_PACK_VERIFY_ONLINE", "0")
	catalog.Register(a)
	member.Register(a)
	packs.Register(a)
	content.Register(a)
	if _, e := New(a); e != nil {
		t.Fatal(e)
	}
	f := directoryFixture{t, a}
	for _, id := range []string{"user", "admin"} {
		f.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, id, id, id)
		end := core.Now() + 600000
		f.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, id, id, core.Digest(id), end, end)
	}
	return f
}
func (f directoryFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, e := f.app.DB.Exec(q, args...); e != nil {
		f.t.Fatal(e)
	}
}
func (f directoryFixture) seed(n int) {
	f.exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,created_at,updated_at) VALUES('repo','1','repo/demo','https://example.invalid',1,1)`)
	for i := range n {
		f.exec(`INSERT INTO plugins(id,repository_id,plugin_path,display_name,description,created_at,updated_at) VALUES(?,?,?,?,'a <script>bad()</script>',1,1)`, fmt.Sprintf("p%d", i), "repo", fmt.Sprintf("plugins/%d", i), fmt.Sprintf("测试插件%d", i))
	}
}
func (f directoryFixture) request(user, method, path, body string, code int) string {
	f.t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	if user != "" {
		r.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: user})
	}
	f.app.ServeHTTP(w, r)
	if w.Code != code {
		f.t.Fatalf("%s %s as %q: %d want %d: %.500s", method, path, user, w.Code, code, w.Body.String())
	}
	return w.Body.String()
}
func (f directoryFixture) page(user, path string, wants ...string) string {
	f.t.Helper()
	body := f.request(user, "GET", path, "", 200)
	for _, s := range wants {
		if !strings.Contains(body, s) {
			f.t.Errorf("%s missing %q", path, s)
		}
	}
	for _, bad := range []string{"#ZgotmplZ", "<no value>", "<script>bad()"} {
		if strings.Contains(body, bad) {
			f.t.Errorf("%s invalid HTML contains %q", path, bad)
		}
	}
	return body
}
func (f directoryFixture) post(path, body string, code int) core.M {
	f.t.Helper()
	var response struct {
		Data core.M `json:"data"`
	}
	if e := json.Unmarshal([]byte(f.request("user", "POST", path, body, code)), &response); e != nil {
		f.t.Fatal(e)
	}
	return response.Data
}
func TestDirectoryBrowse(t *testing.T) {
	f := directoryTest(t)
	f.page("", "/", "暂无公开评测", "还没有收录任何插件")
	f.page("", "/spec", "五种结论怎么选", "实测记录怎么附", "详细规则原文")
	f.page("", "/plugins", "目录当前为空")
	f.page("", "/plugins/new", "提交插件需要登录", "提交收录")
	f.seed(13)
	f.page("", "/", "home-view-switch", "近期更新插件", "测试插件0")
	f.page("", "/plugins?q=repo&cat=__none__&has_reviews=no&page=2", `data-page="2"`, `data-total-pages="2"`, `data-total="13"`, `cat=__none__&amp;has_reviews=no&amp;q=repo`, `name="page"`)
	f.page("", "/plugins?page=99", "回到第 1 页")
	f.page("", "/plugins?q=missing", "清除全部条件")
	f.page("", "/plugins?assessment=security", `name="security" value="yes"`)
	f.page("", "/plugins/p0", "本站评测（0）", "登录后可以在这里写评测", "&lt;script&gt;bad()&lt;/script&gt;")
	f.page("user", "/plugins/p0", "写一篇评测", "反馈资料错误")
	f.request("", "GET", "/plugins/missing", "", 404)
}
func TestDirectoryPublicReviews(t *testing.T) {
	f := directoryTest(t)
	f.seed(3)
	f.exec(`BEGIN;
 INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES('v','review','user','v',1),('w','review','user','w',1);
 INSERT INTO reviews(id,plugin_id,source_kind) VALUES('v','p0','community'),('w','p0','community'); COMMIT;
 INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,assessment_level,submitted_at)
 SELECT id||'-rev',id,1,plugin_id,'评测标题'||id,'body','{}','{}',CASE id WHEN 'v' THEN 'quick' ELSE 'deep' END,1 FROM reviews;
 UPDATE reviews SET published_revision_id=id||'-rev';UPDATE content_entities SET hidden_at=2,hidden_by='admin',hidden_reason='test',visibility_control_version=visibility_control_version+1 WHERE id='w';
 INSERT INTO configuration_revisions VALUES('config',1,1,'{}','{}','test',NULL,1);
 INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES('home.recent_plugin_count','1','config',1);`)
	home := f.page("", "/", "评测标题v", "测试插件0 / plugins/0")
	if strings.Count(home, `class="home-plugin-card"`) != 1 {
		t.Error("home setting ignored")
	}
	detail := f.page("", "/plugins/p0", "评测标题v", "本站评测（1）", "已快测", "未安全审计")
	if strings.Contains(home+detail, "评测标题w") {
		t.Fatal("hidden review appeared")
	}
	f.page("", "/plugins?has_reviews=yes&assessment=quick", `data-total="1"`, "1 篇公开评测")
}
func TestDirectoryModeration(t *testing.T) {
	f := directoryTest(t)
	f.seed(1)
	input := `{"title":"待审示例","purpose":"太短","bodyMarkdown":"这是足够长的组合使用说明，先配置环境，再进行任务编排。","dshVersion":{"kind":"unknown"},"items":[{"pluginId":"p0","pluginVersion":{"kind":"known","value":"1.2.3"},"installTarget":{"kind":"npm","packageName":"demo","version":"1.2.3"}}]}`
	d := f.post("/api/packs", input, 201)
	id := d["releaseId"].(string)
	path := "/packs/" + d["packId"].(string)
	f.post("/api/pack-releases/"+id+"/submit", "", 200)
	f.page("user", "/me/packs", "需补充", "申请复核", "用途说明太短")
	f.post("/api/pack-releases/"+id+"/appeals", `{"message":"请重新核对整合包说明"}`, 200)
	f.page("admin", "/admin/packs", "待复核（1）", "请重新核对整合包说明")
	second := f.post("/api"+path+"/releases", strings.Replace(input, "太短", "详见 https://example.invalid", 1), 201)
	id = second["releaseId"].(string)
	f.post("/api/pack-releases/"+id+"/submit", "", 200)
	f.page("admin", "/admin/packs", "待审核版本（1）", "1 项可自动核验安装")
	f.request("admin", "POST", "/api/pack-releases/"+id+"/review", `{"action":"approve"}`, 200)
	f.exec(`UPDATE plugin_install_checks SET state='ok',completed_at=1`)
	f.page("", path, "复制全部命令", "demo@1.2.3", "待复查（核验已过期）")
}
func TestDirectoryPackPages(t *testing.T) {
	f := directoryTest(t)
	f.seed(1)
	f.request("", "GET", "/me/packs", "", 303)
	f.request("user", "GET", "/admin/packs", "", 403)
	f.request("user", "GET", "/me/packs?tab=favorites", "", 307)
	f.page("", "/packs", "共 0 个")
	f.page("admin", "/admin/packs", "当前没有待审核的整合包")
	f.page("user", "/me/packs", "还没有整合包")
	f.post("/api/me/favorites", `{"kind":"plugin","targetId":"p0"}`, 200)
	f.page("user", "/me/packs/new", "从收藏夹加入", "测试插件0", "发布第 1 版")
	d := f.post("/api/packs", `{"title":"整合示例","purpose":"整合包示例用途","bodyMarkdown":"**操作**：这是足够长的组合使用说明，先配置环境，再进行任务编排。","dshVersion":{"kind":"unknown"},"items":[{"pluginId":"p0","pluginVersion":{"kind":"unknown"}}]}`, 201)
	id := d["releaseId"].(string)
	path := "/packs/" + d["packId"].(string)
	edit := "/me/packs/releases/" + id + "/edit"
	f.page("user", edit, "保存并返回", `data-autosave="5"`, "整合示例")
	f.request("admin", "GET", edit, "", 404)
	f.request("", "GET", path, "", 404)
	f.page("user", path, "当前没有可公开的版本")
	f.page("user", "/me/packs", "未提交", "提交审核")
	f.post("/api/pack-releases/"+id+"/submit", "", 200)
	f.page("user", edit, "只有未上传或被拒绝的版本可以编辑")
	f.page("", "/packs?q=整合", "整合示例", "共 1 个")
	f.page("", path, "整合示例", "待核实", "<strong>操作</strong>", "还没有评论")
	f.page("user", path+"?v=1", "写测评", "发表评论")
	f.page("user", path+"/review/new?v=1", "发表测评", "整合示例")
	if body := f.page("user", "/me/packs/new?from="+id, "创建新版本草稿"); strings.Count(body, `data-plugin="p0"`) != 1 {
		t.Fatal("snapshot and favorite duplicated in release form")
	}
	f.post("/api"+path+"/releases/"+id+"/withdraw", "{}", 200)
	if strings.Contains(f.page("", path+"?v=1", "你指定的第 1 版当前不可公开"), "整合示例") {
		t.Fatal("withdrawn release leaked")
	}
}
