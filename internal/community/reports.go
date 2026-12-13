package community

import (
	"database/sql"
	"errors"
	"regexp"
	"slices"
	"strings"

	"review/internal/core"
)

var targetLabels = map[string]string{"review": "评测", "pack_release": "整合包版本", "comment": "评论", "post": "讨论区帖子", "forum_reply": "讨论区回复"}
var reportReasons = []string{"spam", "abuse", "misinformation", "copyright", "other"}
var whitespace = regexp.MustCompile(`[\s\p{Z}]+`)

// A comment references its parent entity. Forum targets have no content entity.
func reportEntity(tx *sql.Tx, kind, id string) (any, error) {
	entity := id
	switch kind {
	case "post":
		var status, state string
		e := tx.QueryRow(`SELECT status,review_state FROM forum_posts WHERE id=?`, id).Scan(&status, &state)
		if errors.Is(e, sql.ErrNoRows) {
			return nil, missing("要举报的帖子不存在。")
		}
		if e != nil {
			return nil, e
		}
		if status == "deleted" {
			return nil, missing("该帖子已被删除。")
		}
		if state != "published" {
			return nil, missing("该帖子正在审核中。")
		}
		return nil, nil
	case "forum_reply":
		var status, parent, state string
		e := tx.QueryRow(`SELECT r.status,p.status,p.review_state FROM forum_post_replies r JOIN forum_posts p ON p.id=r.post_id WHERE r.id=?`, id).Scan(&status, &parent, &state)
		if errors.Is(e, sql.ErrNoRows) {
			return nil, missing("要举报的回复不存在。")
		}
		if e != nil {
			return nil, e
		}
		if status == "deleted" {
			return nil, missing("该回复已被删除。")
		}
		if parent == "deleted" {
			return nil, missing("该回复所属帖子已被删除。")
		}
		if state != "published" {
			return nil, missing("该帖子正在审核中。")
		}
		return nil, nil
	case "comment":
		var deleted, hidden bool
		e := tx.QueryRow(`SELECT content_entity_id,deleted_at IS NOT NULL,hidden_at IS NOT NULL FROM comments WHERE id=?`, id).Scan(&entity, &deleted, &hidden)
		if errors.Is(e, sql.ErrNoRows) {
			return nil, missing("要举报的评论不存在。")
		}
		if e != nil {
			return nil, e
		}
		if deleted {
			return nil, missing("该评论已被作者删除。")
		}
		if hidden {
			return nil, missing("该评论已被隐藏。")
		}
	}
	var typ string
	var available, published bool
	e := tx.QueryRow(`SELECT c.content_type,c.withdrawn_at IS NULL AND c.hidden_at IS NULL,
 CASE WHEN c.content_type='pack_release' THEN EXISTS(SELECT 1 FROM plugin_pack_releases rel JOIN plugin_packs p ON p.id=rel.pack_id WHERE rel.id=c.id AND rel.release_number IS NOT NULL)
 ELSE EXISTS(SELECT 1 FROM reviews r JOIN review_revisions v ON v.id=r.published_revision_id AND v.review_id=r.id WHERE r.id=c.id)
 OR EXISTS(SELECT 1 FROM pack_reviews r JOIN pack_review_revisions v ON v.id=r.published_revision_id AND v.review_id=r.id WHERE r.id=c.id) END
 FROM content_entities c WHERE c.id=?`, entity).Scan(&typ, &available, &published)
	if errors.Is(e, sql.ErrNoRows) || e == nil && kind != "comment" && kind != typ {
		return nil, missing("要举报的" + targetLabels[kind] + "不存在。")
	}
	if e != nil {
		return nil, e
	}
	if kind == "pack_release" && !published {
		return nil, missing("该整合包版本尚未发布，无法举报。")
	}
	if !published || !available {
		label := targetLabels[kind]
		if kind == "comment" {
			label += "所属内容"
		}
		return nil, missing("该" + label + "当前不可见，无法举报。")
	}
	return entity, nil
}
func reportCreate(r *request) (any, error) {
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	kind, target, reason, detail := text(b["targetKind"]), text(b["targetId"]), text(b["reason"]), trim(b["detail"])
	if targetLabels[kind] == "" {
		return nil, field("举报目标类型不合法。", "targetKind", "review / comment / pack_release")
	}
	if trim(target) == "" {
		return nil, field("缺少举报目标。", "targetId", "必填")
	}
	if !slices.Contains(reportReasons, reason) {
		return nil, field("举报原因不合法。", "reason", "可选："+strings.Join(reportReasons, " / "))
	}
	return limitedCreate(r, "report", func(tx *sql.Tx, now int64) (string, bool, error) {
		if length(detail) > 2000 {
			return "", false, field("补充说明最多 2000 字。", "detail", "过长")
		}
		entity, e := reportEntity(tx, kind, target)
		if e != nil {
			return "", false, e
		}
		var comment, post, reply any
		column := "content_entity_id"
		switch kind {
		case "comment":
			column, comment = "comment_id", target
		case "post":
			column, post = "post_id", target
		case "forum_reply":
			column, reply = "forum_reply_id", target
		}
		var id string
		e = tx.QueryRow(`SELECT id FROM reports WHERE reporter_id=? AND target_kind=? AND `+column+`=? AND reason=? AND state='open'`, r.UserID, kind, target, reason).Scan(&id)
		if e == nil {
			return id, false, nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return "", false, e
		}
		id = core.ID()
		_, e = tx.Exec(`INSERT INTO reports(id,reporter_id,target_kind,content_entity_id,comment_id,post_id,forum_reply_id,reason,detail,state,created_at) VALUES(?,?,?,?,?,?,?,?,?,'open',?)`, id, r.UserID, kind, entity, comment, post, reply, reason, nullable(detail), now)
		return id, true, e
	})
}
func reportsList(r *request) (any, error) {
	state := r.Query("state")
	if !r.R.URL.Query().Has("state") {
		state = "open"
	}
	if !slices.Contains([]string{"open", "resolved", "dismissed", "all"}, state) {
		return nil, field("未知的举报状态。", "state", "可选：open / resolved / dismissed / all")
	}
	rows, e := query(r.DB, `SELECT rp.id AS reportId,rp.target_kind AS targetKind,rp.content_entity_id AS contentEntityId,rp.comment_id AS commentId,rp.post_id AS postId,rp.forum_reply_id AS forumReplyId,rp.reason,rp.detail,rp.state,rp.created_at AS createdAt,u.nickname AS reporterNickname,
 CASE rp.target_kind WHEN 'post' THEN p.title WHEN 'review' THEN coalesce(v.title,pv.title,'（评测）') WHEN 'pack_release' THEN coalesce(rel.title,'（整合包版本）') END AS title,
 CASE rp.target_kind WHEN 'forum_reply' THEN f.body_md WHEN 'post' THEN p.body_md WHEN 'comment' THEN coalesce(cv.body,'（评论）') END AS body,
 CASE WHEN p.id IS NOT NULL THEN '/forum/'||b.slug||'/'||p.id WHEN rel.id IS NOT NULL THEN '/packs/'||rel.pack_id||coalesce('?v='||rel.release_number,'') ELSE '/reviews/'||rp.content_entity_id END AS targetHref
 FROM reports rp JOIN users u ON u.id=rp.reporter_id
 LEFT JOIN forum_post_replies f ON f.id=rp.forum_reply_id LEFT JOIN forum_posts p ON p.id=coalesce(rp.post_id,f.post_id) LEFT JOIN forum_boards b ON b.id=p.board_id
 LEFT JOIN reviews r ON r.id=rp.content_entity_id LEFT JOIN review_revisions v ON v.id=r.published_revision_id
 LEFT JOIN pack_reviews pr ON pr.id=rp.content_entity_id LEFT JOIN pack_review_revisions pv ON pv.id=pr.published_revision_id
 LEFT JOIN plugin_pack_releases rel ON rel.id=rp.content_entity_id LEFT JOIN comments c ON c.id=rp.comment_id LEFT JOIN comment_revisions cv ON cv.id=c.published_revision_id
 WHERE ?='all' OR rp.state=? ORDER BY rp.created_at,rp.id LIMIT 50`, state, state)
	if e != nil {
		return nil, e
	}
	for _, row := range rows {
		title, body := text(row["title"]), whitespace.ReplaceAllString(text(row["body"]), " ")
		delete(row, "title")
		delete(row, "body")
		switch row["targetKind"] {
		case "post":
			row["targetExcerpt"] = title + "：" + prefix(body, 60)
		case "forum_reply":
			row["targetExcerpt"] = "回复：" + prefix(body, 60)
		case "comment":
			row["targetExcerpt"] = prefix(body, 120)
		default:
			row["targetExcerpt"] = prefix(title, 120)
		}
	}
	return M{"reports": rows}, nil
}

type report struct {
	id, kind, reporter, target, state string
	entity                            *string
}

func (rp report) hide(tx *sql.Tx, admin, reason string, now int64) (string, error) {
	var author, typ string
	var e error
	reason = "举报处理：" + reason
	snapshot := M{"hidden_at": now, "target_kind": rp.kind}
	switch rp.kind {
	case "review", "pack_release":
		typ = "content_entity"
		e = tx.QueryRow(`SELECT author_id FROM content_entities WHERE id=?`, rp.target).Scan(&author)
		if e != nil {
			return "", e
		}
		_, e = tx.Exec(`UPDATE content_entities SET hidden_at=?,hidden_by=?,hidden_reason=?,visibility_control_version=visibility_control_version+1 WHERE id=? AND hidden_at IS NULL`, now, admin, reason, rp.target)
	case "comment":
		typ = "comment"
		delete(snapshot, "target_kind")
		e = tx.QueryRow(`SELECT author_id FROM comments WHERE id=?`, rp.target).Scan(&author)
		if e != nil {
			return "", e
		}
		_, e = tx.Exec(`UPDATE comments SET hidden_at=?,hidden_by=?,hidden_reason=? WHERE id=? AND hidden_at IS NULL`, now, admin, reason, rp.target)
	case "post", "forum_reply":
		snapshot = M{"deleted_at": now, "target_kind": rp.kind}
		table := "forum_posts"
		typ = "forum_post"
		if rp.kind == "forum_reply" {
			table = "forum_post_replies"
			typ = "forum_reply"
		}
		e = tx.QueryRow(`SELECT author_id FROM `+table+` WHERE id=?`, rp.target).Scan(&author)
		if e != nil {
			return "", e
		}
		res, err := tx.Exec(`UPDATE `+table+` SET status='deleted',deleted_by=?,deleted_at=?,updated_at=? WHERE id=? AND status='published'`, admin, now, now, rp.target)
		if err != nil {
			return "", err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return "", err
		}
		if n > 0 && rp.kind == "forum_reply" {
			_, e = tx.Exec(`UPDATE forum_posts SET reply_count=max(reply_count-1,0),updated_at=? WHERE id=(SELECT post_id FROM forum_post_replies WHERE id=? AND parent_id IS NULL)`, now, rp.target)
		}
	}
	if e != nil {
		return "", e
	}
	return author, record(tx, now, "report.hide", "report_hide:"+rp.id, "admin", admin, typ, rp.target, snapshot, M{"report_id": rp.id, "hidden": true}, reason)
}
func reportHandle(r *request) (any, error) {
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	action := text(b["action"])
	if !slices.Contains([]string{"hide", "dismiss", "request_evidence"}, action) {
		return nil, field("处理动作不合法。", "action", "可选：hide / dismiss / request_evidence")
	}
	if _, ok := b["reason"].(string); !ok {
		return nil, field("缺少处理原因。", "reason", "必填")
	}
	reason := trim(b["reason"])
	if reason == "" {
		return nil, field("处理举报必须填写原因。", "reason", "必填")
	}
	return transaction(r, func(tx *sql.Tx) (any, error) {
		rp := report{id: r.Param("reportId")}
		e := tx.QueryRow(`SELECT target_kind,reporter_id,content_entity_id,coalesce(forum_reply_id,post_id,comment_id,content_entity_id),state FROM reports WHERE id=?`, rp.id).Scan(&rp.kind, &rp.reporter, &rp.entity, &rp.target, &rp.state)
		if errors.Is(e, sql.ErrNoRows) {
			return nil, missing("举报不存在（可能已被删除）。")
		}
		if e != nil {
			return nil, e
		}
		if rp.state != "open" {
			return nil, conflict("这条举报已经处理过了。", M{"state": rp.state})
		}
		now := core.Now()
		if _, e = tx.Exec(`INSERT INTO report_handling_records(id,report_id,handled_by,action,reason,created_at) VALUES(?,?,?,?,?,?)`, core.ID(), rp.id, r.UserID, action, reason, now); e != nil {
			return nil, e
		}
		label := targetLabels[rp.kind]
		msg := "你的举报需要补充证据，请补充后重新提交。说明：" + reason
		author := ""
		switch action {
		case "hide":
			rp.state = "resolved"
			msg = "你的举报已处理：" + label + "已隐藏。原因：" + reason
			author, e = rp.hide(tx, r.UserID, reason, now)
			if e != nil {
				return nil, e
			}
		case "dismiss":
			rp.state = "dismissed"
			msg = "你的举报已核实：未发现违规，未做修改。说明：" + reason
		}
		if _, e = tx.Exec(`UPDATE reports SET state=? WHERE id=?`, rp.state, rp.id); e != nil {
			return nil, e
		}
		send := func(uid, detail string) (int64, error) {
			return notify(tx, now, "moderation_result", uid, r.UserID, "report_handled:"+rp.id+":"+uid+":"+action, detail, "", rp.entity)
		}
		count, e := send(rp.reporter, msg)
		if e != nil {
			return nil, e
		}
		if author != "" && author != rp.reporter {
			n, e := send(author, "你发布的"+label+"已被管理员隐藏。原因："+reason+"。如有异议可联系管理员。")
			if e != nil {
				return nil, e
			}
			count += n
		}
		return M{"reportId": rp.id, "state": rp.state, "action": action, "notified": count}, nil
	})
}
