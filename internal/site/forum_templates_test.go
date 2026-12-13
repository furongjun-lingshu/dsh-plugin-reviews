package site

import (
	"bytes"
	"fmt"
	"html/template"
	"strings"
	"testing"

	"review/internal/core"
)

func TestForumPageTemplates(t *testing.T) {
	funcs := template.FuncMap{
		"date": func(ms any) string { return fmt.Sprint(ms) },
		"md":   func(s string) template.HTML { return template.HTML(core.Markdown(s)) },
		"dict": func(args ...any) core.M {
			m := core.M{}
			for i := 0; i < len(args); i += 2 {
				m[args[i].(string)] = args[i+1]
			}
			return m
		},
	}
	tmpl, err := template.New("root").Funcs(funcs).ParseGlob("templates/forum*.html")
	if err != nil {
		t.Fatal(err)
	}
	render := func(name string, data core.M, expected ...string) string {
		t.Helper()
		var buf bytes.Buffer
		if err := tmpl.ExecuteTemplate(&buf, name, data); err != nil {
			t.Fatal(err)
		}
		html := buf.String()
		for _, s := range expected {
			if !strings.Contains(html, s) {
				t.Fatalf("%s missing %q in %s", name, s, html)
			}
		}
		for _, s := range []string{"<script>", "#ZgotmplZ", "<no value>"} {
			if strings.Contains(html, s) {
				t.Fatalf("%s rendered %q in %s", name, s, html)
			}
		}
		return html
	}
	b := core.M{"name": "示例<script>", "slug": "demo", "boardId": "board", "canPost": true, "status": "active"}
	render("forum-home", core.M{"items": []core.M{b}}, "示例&lt;script&gt;", "/forum/demo")
	p := core.M{"postId": "post", "boardSlug": "demo", "boardName": "示例", "title": "标题<script>", "bodyMd": "**正文**", "user": "alice", "canReply": true, "canDelete": true, "canEdit": true, "status": "published", "published": true, "likeCount": 1, "replyCount": 2}
	render("forum-board", core.M{"board": b, "items": []core.M{p}, "sort": "last_reply", "has_next": true, "next": 2}, "/forum/demo/post", "?page=2&amp;sort=last_reply", "/forum/new?board=demo")
	p["replies"] = []core.M{{"replyId": "a", "authorId": "bob", "bodyMd": "顶层", "status": "published", "children": []core.M{{"replyId": "b", "parentId": "a", "authorId": "alice", "bodyMd": "第二层", "status": "published"}}}}
	html := render("forum-post", p, "<strong>正文</strong>", "reply-a", "reply-b", "第二层", "/forum/edit/post", `data-forum-like="replies"`)
	if strings.Count(html, `data-forum-form="reply"`) != 2 || strings.Count(html, "data-forum-upload") != 1 {
		t.Fatal("only the post and root replies should accept replies; only root replies accept uploads")
	}
	p["user"] = ""
	p["canEdit"] = false
	p["canDelete"] = false
	html = render("forum-post", p, "登录后回复")
	if strings.Contains(html, "data-forum-delete") || strings.Contains(html, "data-forum-favorite") {
		t.Fatal("anonymous write actions visible")
	}
	p["bodyMd"] = "</textarea><script>"
	render("forum-edit", p, "&lt;/textarea&gt;&lt;script&gt;")
	render("forum-new", core.M{"draft": core.M{}, "boards": []core.M{b}, "selected": b}, "存草稿", "forum-title")
	render("forum-new", core.M{"draft": core.M{"draftId": "d", "fileIds": []string{"file"}, "title": "草稿"}, "boards": []core.M{b}, "selected": b}, "更新草稿", `value="file"`)
	apps := core.M{"status": "pending", "items": []core.M{{"status": "pending", "reason": "理由<script>", "applicationId": "id"}}}
	render("forum-applications", apps, "我的申请（1）", "待审核")
	render("forum-admin", apps, "理由&lt;script&gt;", `value="approve"`, `value="reject"`)
}
