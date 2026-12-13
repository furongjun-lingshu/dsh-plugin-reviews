package forum

import (
	"review/internal/core"
	"strings"
	"testing"
)

func TestPostsAndVisibility(t *testing.T) {
	f := setup(t)
	board := f.board()
	f.manage(200, "admin", board, "transfer_owner", M{"userId": "bob"})
	f.manage(200, "bob", board, "appoint_moderator", M{"userId": "mod"})
	one, two := f.post("alice", "第一篇"), f.post("alice", "第二篇")
	const posts = "/api/forum/posts"
	path := posts + "/" + one
	f.exec(`UPDATE forum_posts SET created_at=1,last_reply_at=? WHERE id=?`, core.Now()+10000, one)
	page := f.call(200, "", "GET", posts+"?boardSlug=general&pageSize=1", nil)
	check(t, page, "has_next", true)
	check(t, first(page), "postId", two)
	check(t, first(page), "excerpt", "正文 文档")
	check(t, first(f.call(200, "", "GET", "/api/forum/boards/general/posts?sort=last_reply", nil)), "postId", one)
	f.call(403, "alice", "POST", path+"/pin", M{"pinned": true})
	f.call(200, "mod", "POST", path+"/pin", M{"pinned": true})
	check(t, first(f.call(200, "", "GET", posts+"?boardSlug=general", nil)), "isPinned", true)
	for _, v := range []bool{true, false} {
		check(t, f.call(200, "bob", "POST", path+"/like", nil), "liked", v)
		check(t, f.call(200, "bob", "GET", path, nil), "likedByMe", v)
	}
	blocked := M{"title": "待审标题", "bodyMd": "加微信"}
	f.call(403, "mod", "PATCH", path, blocked)
	f.call(200, "alice", "PATCH", path, blocked)
	for _, user := range []string{"", "mod", "bob"} {
		m := f.call(200, user, "GET", path, nil)
		check(t, m, "bodyMd", nil)
		check(t, m, "title", "（内容不可见）")
	}
	check(t, f.call(200, "admin", "GET", path, nil), "bodyMd", "加微信")
	check(t, f.call(200, "", "GET", posts+"?boardSlug=general", nil), "total", float64(1))
	check(t, f.call(200, "alice", "GET", "/api/me/forum-posts", nil), "total", float64(2))
	f.call(200, "bob", "PATCH", path, M{"title": "修改", "bodyMd": "已修正"})
	f.count(3, `SELECT COUNT(*) FROM forum_post_screenings WHERE post_id=?`, one)
	f.call(200, "mod", "DELETE", path, nil)
	f.call(200, "admin", "DELETE", path, nil)
	check(t, f.call(200, "", "GET", path, nil), "bodyMd", nil)
	check(t, f.call(200, "mod", "GET", path, nil), "bodyMd", "已修正")
	check(t, first(f.call(200, "alice", "GET", "/api/me/forum-posts?status=deleted", nil)), "postId", one)
	f.call(400, "alice", "POST", path+"/like", nil)
	f.call(400, "alice", "POST", path+"/replies", M{"bodyMd": "不能回复"})
}

func TestReplyTree(t *testing.T) {
	f := setup(t)
	one, two := f.post("alice", "一个"), f.post("bob", "两个")
	path := "/api/forum/posts/" + one
	replies := path + "/replies"
	parent := f.call(201, "bob", "POST", replies, M{"bodyMd": "回应"})["replyId"].(string)
	childBody := M{"parentId": parent, "bodyMd": "再回应"}
	child := f.call(201, "alice", "POST", replies, childBody)["replyId"].(string)
	f.call(400, "bob", "POST", replies, M{"parentId": child, "bodyMd": "第三层"})
	f.call(400, "bob", "POST", "/api/forum/posts/"+two+"/replies", childBody)
	f.call(400, "alice", "POST", replies, M{"bodyMd": "嵌套图片", "parentId": parent, "fileIds": []string{"any"}})
	f.count(1, `SELECT COUNT(*) FROM notifications WHERE kind='forum_reply' AND deduplication_key=?`, "forum_reply:"+parent+":alice")
	f.count(1, `SELECT COUNT(*) FROM notifications WHERE kind='forum_reply_to_reply' AND recipient_id='bob'`)
	f.call(400, "alice", "POST", "/api/forum/replies/"+child+"/like", nil)
	url := "/api/forum/replies/" + parent
	f.call(200, "alice", "POST", url+"/like", nil)
	check(t, first(f.call(200, "alice", "GET", replies, nil)), "likedByMe", true)
	f.call(403, "alice", "DELETE", url, nil)
	for range 2 {
		f.call(200, "bob", "DELETE", url, nil)
	}
	check(t, f.call(200, "", "GET", path, nil), "replyCount", float64(1))
	tree := f.call(200, "", "GET", replies, nil)
	check(t, tree, "total", float64(2))
	top := first(tree)
	check(t, top, "bodyMd", nil)
	check(t, top["children"].([]any)[0].(M), "replyId", child)
	check(t, first(f.call(200, "bob", "GET", replies, nil)), "bodyMd", "回应")
	f.call(201, "alice", "POST", replies, M{"bodyMd": "自回复"})
	f.count(2, `SELECT COUNT(*) FROM notifications`)
}

func TestDraftPublicationAndFiles(t *testing.T) {
	f := setup(t)
	board := f.board()
	f.setting("rate_limits.forum_post_per_hour", "1")
	f.setting("forum.banned_words", `"自定义"`)
	const attachments = "/api/forum/attachments"
	const drafts = "/api/forum/drafts"
	registered := f.call(201, "alice", "POST", attachments, M{"originalFilename": " test.png "})
	id := registered["attachmentId"].(string)
	check(t, registered, "uploadUrl", "/api/attachments/"+id+"/file")
	f.count(1, `SELECT count(*) FROM attachments WHERE id=? AND original_filename='test.png' AND processing_state='pending'`, id)
	for _, role := range []string{"original", "display"} {
		f.exec(`INSERT INTO attachment_files(id,attachment_id,variant_key,variant_role,mime_type,byte_size,width,height,content_hash,processing_state,created_at) VALUES(?,?,?,?,'image/png',1,1,1,?,'ready',1)`, role, id, role, role, strings.Repeat("a", 64))
	}
	body := M{"boardId": board, "title": "保存标题", "attachmentIds": []string{id, "display", id}}
	f.call(400, "alice", "POST", drafts, body)
	f.exec(`UPDATE attachments SET processing_state='ready',ready_at=? WHERE id=?`, core.Now(), id)
	f.call(403, "bob", "POST", drafts, body)
	f.call(400, "alice", "POST", drafts, M{"boardId": board, "fileIds": []string{"original"}})
	draft := f.call(201, "alice", "POST", drafts, body)["draftId"].(string)
	path := drafts + "/" + draft
	for _, verb := range []string{"GET", "PATCH", "POST", "DELETE"} {
		f.call(400, "bob", verb, path, M{"title": "他人的草稿"})
	}
	f.call(400, "alice", "POST", path, nil)
	f.call(200, "alice", "PATCH", path, M{"bodyMd": "自定义词"})
	saved := first(f.call(200, "alice", "GET", drafts, nil))
	check(t, saved, "title", "保存标题")
	if ids := saved["fileIds"].([]any); len(ids) != 1 || ids[0] != "display" {
		t.Fatal(saved)
	}
	// Fail the last SQL statement, after the post, links, screening and rate
	// limit have been written. A retry must create just one post and one charge.
	f.exec(`CREATE TRIGGER fail_publication BEFORE DELETE ON forum_post_drafts BEGIN SELECT RAISE(ABORT,'simulated failure'); END`)
	f.call(500, "alice", "POST", path, nil)
	for _, table := range []string{"forum_posts", "forum_post_attachment_links", "forum_post_screenings", "rate_limiter_flexible"} {
		f.count(0, `SELECT COUNT(*) FROM `+table)
	}
	f.count(1, `SELECT COUNT(*) FROM forum_post_draft_attachment_links`)
	f.exec(`DROP TRIGGER fail_publication`)
	result := f.call(201, "alice", "POST", path, nil)
	check(t, result, "pendingReview", true)
	f.count(1, `SELECT COUNT(*) FROM forum_post_attachment_links WHERE post_id=? AND file_id='display'`, result["postId"])
	f.call(400, "alice", "GET", path, nil)
	f.call(400, "alice", "POST", path, nil)
	check(t, f.call(429, "alice", "POST", "/api/forum/posts", M{"boardSlug": "general", "title": "再发", "bodyMd": "正文"}), "code", "rate_limited")
	f.exec(`UPDATE rate_limiter_flexible SET expire=0`)
	f.post("alice", "额度重置")
}

func TestDraftLimitAndPatch(t *testing.T) {
	f := setup(t)
	board := f.board()
	const path = "/api/forum/drafts"
	f.exec(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<101) INSERT INTO forum_post_drafts(id,author_id,board_id,created_at,updated_at) SELECT 'draft-'||x,'alice',?,x,x FROM n`, board)
	list := f.call(200, "alice", "GET", path, nil)
	check(t, list, "total", float64(101))
	if len(list["items"].([]any)) != 100 {
		t.Fatal("draft limit")
	}
	f.call(400, "alice", "POST", path, M{"boardId": board})
	f.call(200, "alice", "POST", path, M{"draftId": "draft-1", "bodyMd": "仍然可以编辑"})
	check(t, f.call(200, "alice", "GET", path+"/draft-1", nil), "bodyMd", "仍然可以编辑")
	f.call(200, "alice", "DELETE", path+"/draft-1", nil)
	f.call(400, "alice", "POST", path, M{"boardId": board})
}
