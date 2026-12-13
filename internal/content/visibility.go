package content

import (
	"database/sql"
	"review/internal/core"
)

type visibility struct {
	author               string
	version              int64
	published, withdrawn bool
	hidden               *int64
}

func (v visibility) public() bool { return v.published && !v.withdrawn && v.hidden == nil }
func resolve(tx *sql.Tx, id string) (visibility, error) {
	var v visibility
	e := tx.QueryRow(`SELECT ce.author_id,ce.visibility_control_version,ce.withdrawn_at IS NOT NULL,ce.hidden_at,
 EXISTS(SELECT 1 FROM reviews r JOIN review_revisions v ON v.id=r.published_revision_id AND v.review_id=r.id WHERE r.id=ce.id)
 OR EXISTS(SELECT 1 FROM plugin_pack_releases rel JOIN plugin_packs p ON p.id=rel.pack_id WHERE rel.id=ce.id AND rel.release_number IS NOT NULL)
 OR EXISTS(SELECT 1 FROM pack_reviews pr JOIN pack_review_revisions v ON v.id=pr.published_revision_id AND v.review_id=pr.id WHERE pr.id=ce.id)
 FROM content_entities ce WHERE ce.id=?`, id).Scan(&v.author, &v.version, &v.withdrawn, &v.hidden, &v.published)
	return v, missing(e)
}
func mustPublic(tx *sql.Tx, id string) error {
	v, e := resolve(tx, id)
	if e != nil {
		return e
	}
	if !v.public() {
		return core.Missing()
	}
	return nil
}
func control(r *request) (any, error) {
	b, e := bind(r)
	if e != nil {
		return nil, e
	}
	id := r.Param("reviewId")
	reason, key := text(b["reason"]), text(b["requestKey"])
	action, kind, versionKey := "withdraw", "user", "expectedControlVersion"
	if id == "" {
		id = r.Param("contentId")
		action = text(b["action"])
		kind = "admin"
		versionKey = "expectedVisibilityControlVersion"
		if action != "hide" && action != "unhide" {
			return nil, field("action", "action 只能是 hide 或 unhide。")
		}
		if blank(reason) {
			return nil, field("reason", "必须填写原因。")
		}
		if _, ok := b[versionKey]; !ok {
			b[versionKey] = b["expected_visibility_control_version"]
		}
		if _, ok := b["requestKey"]; !ok {
			key = text(b["request_key"])
		}
	} else if blank(reason) {
		reason = "作者撤回（未填写原因）"
	}
	expected, ok := integer(b[versionKey])
	if !ok {
		return nil, field(versionKey, "缺少预期可见性控制版本。")
	}
	if blank(key) {
		return nil, field("requestKey", "缺少请求标识。")
	}
	if e = checkID(id, "entity_id"); e != nil {
		return nil, e
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		v, e := resolve(tx, id)
		if e != nil {
			return nil, e
		}
		if action == "withdraw" && v.author != r.UserID {
			return nil, core.Forbidden()
		}
		if v.version != expected {
			return nil, stale("可见性状态已被其他操作改变，请刷新后重试。", M{"current_version": v.version, "expected_version": expected})
		}
		now := core.Now()
		snap := M{"visibility_control_version": expected + 1}
		changes := M{}
		var res sql.Result
		switch action {
		case "withdraw":
			res, e = tx.Exec(`UPDATE content_entities SET withdrawn_at=?,withdrawal_reason=?,visibility_control_version=visibility_control_version+1 WHERE id=? AND review_id=? AND visibility_control_version=? AND withdrawn_at IS NULL AND hidden_at IS NULL`, now, reason, id, id, expected)
			snap["withdrawn_at"] = now
			changes = M{"withdrawn": true, "reason": reason}
		case "hide":
			res, e = tx.Exec(`UPDATE content_entities SET hidden_at=?,hidden_by=?,hidden_reason=?,visibility_control_version=visibility_control_version+1 WHERE id=? AND visibility_control_version=? AND hidden_at IS NULL`, now, r.UserID, reason, id, expected)
			snap["hidden_at"] = now
			snap["hidden_by"] = r.UserID
			changes["hidden"] = true
		case "unhide":
			res, e = tx.Exec(`UPDATE content_entities SET hidden_at=NULL,hidden_by=NULL,hidden_reason=NULL,visibility_control_version=visibility_control_version+1 WHERE id=? AND visibility_control_version=? AND hidden_at IS NOT NULL`, id, expected)
			snap["hidden_at"] = v.hidden
			changes["hidden"] = false
		}
		if e != nil {
			return nil, e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return nil, e
		}
		if n != 1 {
			return nil, stale("当前可见性状态不允许此操作。", M{"current_version": v.version})
		}
		if e = audit(tx, "content."+action, key, kind, r.UserID, "content_entity", id, snap, changes, reason, nil, now); e != nil {
			return nil, e
		}
		if action == "withdraw" {
			return M{"withdrawnAt": now}, nil
		}
		after, e := resolve(tx, id)
		if e != nil {
			return nil, e
		}
		return M{"action": action, "hidden": after.hidden != nil, "publicly_visible": after.public(), "has_published_revision": after.published, "withdrawn": after.withdrawn, "control_version": after.version, "hidden_at": after.hidden, "replayed": false}, nil
	})
}
