package content

import (
	"database/sql"
	"review/internal/core"
	"strings"
)

// Process handles business state only. The caller owns claiming and completing
// the task. A terminal domain error is distinct from a transient DB failure.
func Process(db *sql.DB, taskType, taskID, submissionID string) error {
	if blank(submissionID) {
		return core.Fail(400, "payload_missing_submission_id", "任务 payload 缺少 submission_id，无法定位提交。")
	}
	if blank(taskID) {
		return core.Invalid("缺少任务标识。")
	}
	switch taskType {
	case "review_check", "review_publish", "comment_check", "comment_publish":
	default:
		return core.Invalid("不支持的任务类型。")
	}
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	s, e := loadSubmission(tx, submissionID)
	if e == sql.ErrNoRows {
		return core.Fail(404, "submission_missing", "提交不存在。")
	}
	if e != nil {
		return e
	}
	kind, op, _ := strings.Cut(taskType, "_")
	if kind+"_revision" != s.kind {
		return terminal(kind, "submission_type_mismatch")
	}
	now := core.Now()
	if op == "check" {
		if e = s.check(tx, taskID, now); e != nil {
			return e
		}
		return tx.Commit()
	}
	if s.state == "published" {
		return nil
	}
	if s.state != "approved" {
		return terminal(kind, "submission_not_approved")
	}
	var reason string
	if kind == "review" {
		reason, e = s.publishReview(tx, taskID, now)
	} else {
		reason, e = s.publishComment(tx, taskID, now)
	}
	if e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	if reason != "" {
		return terminal(kind, reason)
	}
	return nil
}
func terminal(kind, reason string) error {
	prefix := "publish_"
	if kind == "comment" {
		prefix = "comment_publish_"
	}
	return core.Fail(409, prefix+reason, "发布未执行："+reason)
}
func (s submission) publishReview(tx *sql.Tx, task string, now int64) (string, error) {
	var id, plugin string
	var latest *string
	var withdrawn, hidden bool
	e := tx.QueryRow(`SELECT r.id,v.plugin_id,r.latest_submitted_revision_id,ce.withdrawn_at IS NOT NULL,ce.hidden_at IS NOT NULL FROM review_revisions v JOIN reviews r ON r.id=v.review_id JOIN content_entities ce ON ce.id=r.id WHERE v.id=?`, s.rev).Scan(&id, &plugin, &latest, &withdrawn, &hidden)
	if e == sql.ErrNoRows {
		return "revision_missing", nil
	}
	if e != nil {
		return "", e
	}
	if latest == nil || *latest != s.rev {
		return "superseded", s.transition(tx, "ineligible", now)
	}
	if withdrawn {
		return "target_withdrawn", nil
	}
	if hidden {
		return "target_hidden", nil
	}
	if _, e = tx.Exec(`UPDATE reviews SET plugin_id=?,published_revision_id=? WHERE id=?`, plugin, s.rev, id); e != nil {
		return "", e
	}
	if _, e = tx.Exec(`UPDATE content_entities SET first_published_at=COALESCE(first_published_at,?),public_updated_at=? WHERE id=?`, now, now, id); e != nil {
		return "", e
	}
	if e = s.transition(tx, "published", now); e != nil {
		return "", e
	}
	if _, e = tx.Exec(`DELETE FROM review_search WHERE review_id=?`, id); e != nil {
		return "", e
	}
	if _, e = tx.Exec(`INSERT INTO review_search(review_id,title,body,plugin_name) SELECT v.review_id,v.title,v.body_markdown,COALESCE(p.display_name,repo.full_name,'') FROM review_revisions v LEFT JOIN plugins p ON p.id=v.plugin_id LEFT JOIN repositories repo ON repo.id=p.repository_id WHERE v.id=?`, s.rev); e != nil {
		return "", e
	}
	return "", audit(tx, "review.publish", "review_publish:"+s.id, "system", nil, "content_entity", id, M{"submission_id": s.id, "revision_id": s.rev}, M{"published_revision_id": s.rev}, "系统发布：审核通过后由发布任务公开", task, now)
}
func (s submission) publishComment(tx *sql.Tx, task string, now int64) (string, error) {
	var id, author, entity, recipient string
	var latest *string
	var deleted, edit, reply bool
	e := tx.QueryRow(`SELECT c.id,c.author_id,c.content_entity_id,c.latest_submitted_revision_id,c.deleted_at IS NOT NULL,c.published_revision_id IS NOT NULL,c.reply_to_comment_id IS NOT NULL,COALESCE(parent.author_id,ce.author_id) FROM comment_revisions v JOIN comments c ON c.id=v.comment_id JOIN content_entities ce ON ce.id=c.content_entity_id LEFT JOIN comments parent ON parent.id=c.reply_to_comment_id WHERE v.id=?`, s.rev).Scan(&id, &author, &entity, &latest, &deleted, &edit, &reply, &recipient)
	if e == sql.ErrNoRows {
		return "revision_missing", nil
	}
	if e != nil {
		return "", e
	}
	if deleted {
		return "comment_deleted", nil
	}
	if latest != nil && *latest != s.rev {
		return "superseded", nil
	}
	if _, e = tx.Exec(`UPDATE comments SET published_revision_id=?,first_published_at=COALESCE(first_published_at,?),edited_at=CASE WHEN published_revision_id IS NOT NULL THEN ? ELSE edited_at END WHERE id=?`, s.rev, now, now, id); e != nil {
		return "", e
	}
	if recipient != author {
		kind := "comment_on_content"
		if reply {
			kind = "reply_to_comment"
		}
		_, e = tx.Exec(`INSERT INTO notifications(id,recipient_id,kind,actor_id,comment_id,content_entity_id,deduplication_key,created_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(deduplication_key) DO NOTHING`, core.ID(), recipient, kind, author, id, entity, "comment_published:"+id+":"+recipient, now)
		if e != nil {
			return "", e
		}
	}
	if e = s.transition(tx, "published", now); e != nil {
		return "", e
	}
	reason := "系统发布：审核通过后由发布任务公开"
	if edit {
		reason = "系统发布：编辑后的评论替换公开修订"
	}
	return "", audit(tx, "comment.publish", "comment_publish:"+s.id, "system", nil, "comment", id, M{"submission_id": s.id, "revision_id": s.rev, "is_edit": edit}, M{"published_revision_id": s.rev}, reason, task, now)
}
