package content

import (
	"review/internal/core"
	"strings"
	"testing"
)

func TestCommentsAndReplies(t *testing.T) {
	f := setup(t)
	entity := f.published()
	path := "content/" + entity + "/comments"
	req := M{"body": longBody, "requestKey": "comment1"}
	s := f.call("other", "POST", path, req, 202)
	id := text(s["commentId"])
	sub := text(s["submissionId"])
	comment := path + "/" + id
	require(t, s, "created", true)
	require(t, f.call("other", "POST", path, req, 202), "created", false)
	req["body"] = "改了内容"
	require(t, f.call("other", "POST", path, req, 409), "code", "request_key_reused")
	f.want("1", "SELECT points FROM rate_limiter_flexible WHERE key LIKE '%other'")
	require(t, f.call("", "GET", path, nil, 200), "total", float64(0))
	f.process("comment_check", sub, "")
	f.process("comment_publish", sub, "")
	f.process("comment_publish", sub, "")
	first := items(f.call("", "GET", path, nil, 200))[0].(M)
	require(t, first, "body", longBody)
	require(t, first, "editedAt", nil)
	edit := M{"requestKey": "edit1", "body": longBody + "编辑后的内容"}
	f.call("admin", "PUT", comment, edit, 403)
	ed := f.call("other", "PUT", comment, edit, 202)
	require(t, f.call("other", "PUT", comment, edit, 202), "created", false)
	require(t, items(f.call("", "GET", path, nil, 200))[0].(M), "body", longBody)
	f.process("comment_check", text(ed["submissionId"]), "")
	f.process("comment_publish", text(ed["submissionId"]), "")
	edited := items(f.call("", "GET", path, nil, 200))[0].(M)
	require(t, edited, "body", edit["body"])
	require(t, edited, "firstPublishedAt", first["firstPublishedAt"])
	if edited["editedAt"] == nil {
		t.Fatal(edited)
	}
	f.want("1", `SELECT count(*) FROM notifications WHERE kind='comment_on_content' AND recipient_id='author'`)
	t.Setenv("DSH_REVIEW_CONTENT_SCREEN", "")
	reply := f.call("author", "POST", path, M{"body": "作者回复", "requestKey": "reply1", "replyToCommentId": id}, 202)
	rid := text(reply["submissionId"])
	f.process("comment_check", rid, "")
	require(t, f.call("", "GET", comment+"/replies", nil, 200), "total", float64(0))
	f.call("admin", "POST", "admin/submissions/"+rid+"/decisions", M{"requestKey": "decision", "expectedStateVersion": 2, "decision": "approve", "reason": "合法"}, 200)
	f.process("comment_publish", rid, "")
	f.want("1", `SELECT count(*) FROM notifications WHERE kind='reply_to_comment' AND recipient_id='other'`)
	t.Setenv("DSH_REVIEW_CONTENT_SCREEN", "basic")
	nested := f.call("other", "POST", path, M{"body": longBody, "requestKey": "reply2", "replyToCommentId": reply["commentId"]}, 202)
	f.process("comment_check", text(nested["submissionId"]), "")
	f.process("comment_publish", text(nested["submissionId"]), "")
	require(t, f.call("", "GET", comment+"/replies", nil, 200), "total", float64(2))
	require(t, items(f.call("", "GET", path, nil, 200))[0].(M), "replyCount", float64(2))
	path2 := "content/" + f.published() + "/comments"
	f.call("", "GET", path2+"/"+id+"/replies", nil, 404)
	f.call("other", "POST", path2, M{"body": "cross", "requestKey": "x", "replyToCommentId": id}, 404)
	f.call("other", "PUT", path2+"/"+id, edit, 404)
	f.call("author", "DELETE", comment, nil, 403)
	require(t, f.call("other", "DELETE", comment, nil, 200), "hasReplies", true)
	require(t, f.call("other", "DELETE", comment, nil, 200), "alreadyDeleted", true)
	require(t, items(f.call("", "GET", path, nil, 200))[0].(M), "body", "")
}
func TestRejectedAndSuperseded(t *testing.T) {
	f := setup(t)
	t.Setenv("DSH_REVIEW_CONTENT_SCREEN", "basic")
	for _, bad := range []string{"", "短文", strings.Repeat("a", 25), longBody + " BUY-CHEAP-FOLLOWERS"} {
		if basicPass("", bad) {
			t.Fatal("screen accepted", bad)
		}
	}
	s := f.submit()
	id, sub := text(s["reviewId"]), text(s["submissionId"])
	f.process("review_check", sub, "")
	path := "reviews/" + id
	f.call("admin", "POST", path+"/edit-draft", nil, 403)
	revise := func(title string, pv M) string {
		d := f.call("author", "POST", path+"/edit-draft", nil, 200)
		require(t, f.call("author", "POST", path+"/edit-draft", nil, 200), "draftId", d["draftId"])
		draft := f.call("author", "GET", "drafts?draftId="+text(d["draftId"]), nil, 200)
		require(t, draft["payload"].(M), "assessmentLevel", "standard")
		b := submissionBody(text(d["draftId"]))
		b["title"] = title
		b["pluginVersion"] = pv
		out := f.call("author", "PATCH", "drafts", b, 202)
		return text(out["submissionId"])
	}
	invalid := revise("第二版", M{"kind": "known"})
	f.process("review_publish", sub, "publish_superseded")
	f.want("ineligible", `SELECT processing_state FROM content_submissions WHERE id=?`, sub)
	f.process("review_check", invalid, "")
	f.want("plugin_version", `SELECT json_extract(evidence,'$.fields[0].path') FROM content_moderation_records WHERE submission_id=?`, invalid)
	rejected := revise("viagra-online", nil)
	f.process("review_check", rejected, "")
	f.want("needs_changes", `SELECT processing_state FROM content_submissions WHERE id=?`, rejected)
	f.call("", "GET", path, nil, 404)
	success := revise("第三版", nil)
	f.process("review_check", success, "")
	f.process("review_publish", success, "")
	next := revise("第四版", nil)
	f.process("review_check", next, "")
	require(t, f.call("", "GET", path, nil, 200), "title", "第三版")
	require(t, f.call("", "GET", path+"/revisions", nil, 200), "total", float64(1))
	f.process("review_publish", next, "")
	require(t, f.call("", "GET", path, nil, 200), "title", "第四版")
	require(t, f.call("", "GET", path+"/revisions", nil, 200), "total", float64(2))
	f.want("1", `SELECT count(*) FROM review_search WHERE review_id=?`, id)
	hidden := revise("第五版", nil)
	f.process("review_check", hidden, "")
	f.call("admin", "POST", "admin/content/"+id+"/visibility", M{"action": "hide", "reason": "test", "expectedVisibilityControlVersion": 0, "requestKey": "h"}, 200)
	f.process("review_publish", hidden, "publish_target_hidden")
	f.want("第四版", `SELECT title FROM review_search WHERE review_id=?`, id)
}
func TestQueueFailureRollsBack(t *testing.T) {
	f := setup(t)
	d := f.call("author", "POST", "drafts", M{"requestKey": "new", "pluginId": f.plugin}, 201)
	b := submissionBody(text(d["draftId"]))
	f.exec(`CREATE TRIGGER fail_enqueue BEFORE INSERT ON background_tasks BEGIN SELECT RAISE(ABORT,'queue unavailable'); END`)
	f.call("author", "PATCH", "drafts", b, 500)
	f.want("0", `SELECT count(*) FROM review_revisions`)
	f.want("0", `SELECT count(*) FROM content_submissions`)
	f.want("1", `SELECT count(*) FROM content_drafts WHERE deleted_at IS NULL`)
	f.exec(`DROP TRIGGER fail_enqueue`)
	sub := text(f.call("author", "PATCH", "drafts", b, 202)["submissionId"])
	f.process("review_check", sub, "")
	f.exec(`CREATE TRIGGER fail_publish BEFORE INSERT ON background_tasks BEGIN SELECT RAISE(ABORT,'queue unavailable'); END`)
	decision := M{"expectedStateVersion": 2, "requestKey": "approval", "decision": "approve", "reason": "ok"}
	path := "admin/submissions/" + sub + "/decisions"
	f.call("admin", "POST", path, decision, 500)
	f.want("manual_review", `SELECT processing_state FROM content_submissions`)
	f.want("0", `SELECT count(*) FROM notifications`)
	f.want("0", `SELECT count(*) FROM content_moderation_records WHERE actor_kind='admin'`)
	decision["decision"] = "needs_changes"
	require(t, f.call("admin", "POST", path, decision, 200), "publishQueued", false)
	f.want("needs_changes", `SELECT processing_state FROM content_submissions`)
}
func TestDeletedCommentAndLimit(t *testing.T) {
	f := setup(t)
	path := "content/" + f.published() + "/comments"
	s := f.call("other", "POST", path, M{"body": longBody, "requestKey": "first"}, 202)
	sub := text(s["submissionId"])
	f.process("comment_check", sub, "")
	f.call("other", "DELETE", path+"/"+text(s["commentId"]), nil, 200)
	f.process("comment_publish", sub, "comment_publish_comment_deleted")
	f.want("0", `SELECT count(*) FROM comments WHERE published_revision_id IS NOT NULL`)
	f.want("0", `SELECT count(*) FROM notifications`)
	for range 4 {
		f.call("other", "POST", path, M{"body": longBody, "requestKey": core.ID()}, 202)
	}
	require(t, f.call("other", "POST", path, M{"body": longBody, "requestKey": "too many"}, 429), "code", "rate_limited")
}
