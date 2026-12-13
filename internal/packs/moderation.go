package packs

import (
	"database/sql"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"review/internal/core"
)

const systemID = "00000000-0000-7000-8000-000000000000"

func notify(tx *sql.Tx, x release, actor, key, detail string) error {
	if actor == x.author {
		return nil
	}
	if actor == systemID {
		if _, e := tx.Exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,'系统','user','active',0,0) ON CONFLICT(id) DO NOTHING`, actor); e != nil {
			return e
		}
	}
	_, e := tx.Exec(`INSERT INTO notifications(id,recipient_id,kind,actor_id,content_entity_id,deduplication_key,detail,created_at) VALUES(?,?,'moderation_result',?,?,?,?,?) ON CONFLICT(deduplication_key) DO NOTHING`, core.ID(), x.author, actor, x.id, key, detail, core.Now())
	return e
}
func audit(r *request, tx *sql.Tx, action, key, kind, id string, snapshot, changes M, reason string) error {
	_, e := tx.Exec(`INSERT INTO operation_records(id,action_type,operation_key,actor_kind,actor_user_id,target_type,target_id,target_snapshot,changes,reason,request_reference,created_at) VALUES(?,?,?,'admin',?,?,?,?,?,?,?,?)`, core.ID(), action, key, r.UserID, kind, id, encode(snapshot), encode(changes), reason, r.RequestID, core.Now())
	return e
}

func publish(tx *sql.Tx, x release) (int, error) {
	var n int
	if e := tx.QueryRow(`UPDATE plugin_packs SET last_release_number=last_release_number+1 WHERE id=? RETURNING last_release_number`, x.pack).Scan(&n); e != nil {
		return 0, missing(e)
	}
	res, e := tx.Exec(`UPDATE plugin_pack_releases SET release_number=?,review_status='published',review_note=NULL,auto_check_result='pass' WHERE id=? AND release_number IS NULL AND review_status!='published'`, n, x.id)
	if e != nil {
		return 0, e
	}
	if m, _ := res.RowsAffected(); m != 1 {
		return 0, core.Conflict("版本已发布。")
	}
	now := core.Now()
	_, e = tx.Exec(`UPDATE content_entities SET first_published_at=COALESCE(first_published_at,?),public_updated_at=? WHERE id=?`, now, now, x.id)
	return n, e
}

var external = regexp.MustCompile(`(?i)https?://|www\.`)
var secret = regexp.MustCompile(`(?i)(api[_-]?key|password|secret|token)["']?\s*[:=]\s*[^\s<{]`)

func autoCheck(purpose, body, config string, items int) (string, string) {
	switch {
	case items == 0:
		return "needs_info", "插件清单为空，请至少加入一个插件。"
	case length(strings.TrimSpace(purpose)) < 5:
		return "needs_info", "用途说明太短，请补充清楚。"
	case length(strings.TrimSpace(body)) < 20:
		return "needs_info", "组合使用说明太短（至少 20 字），请补充。"
	case secret.MatchString(config):
		return "needs_info", "配置模板可能含明文密钥，请改用占位符。"
	case external.MatchString(purpose) || external.MatchString(body):
		return "manual", "说明中带有外部链接，转人工复核。"
	}
	return "pass", ""
}

func submit(r *request, tx *sql.Tx, _ M) (M, error) {
	x, e := owned(r, tx)
	if e != nil {
		return nil, e
	}
	if e = x.editable(); e != nil {
		return nil, e
	}
	var purpose, body, config string
	var last int64
	if e = tx.QueryRow(`SELECT purpose,body_markdown,coalesce(config_template,''),submitted_at FROM plugin_pack_releases WHERE id=?`, x.id).Scan(&purpose, &body, &config, &last); e != nil {
		return nil, e
	}
	now := max(core.Now(), last+1)
	items, e := rows(tx, `SELECT i.id, i.install_target AS raw, (SELECT coalesce(max(check_sequence),0)+1 FROM plugin_install_checks WHERE release_item_id=i.id) AS seq FROM plugin_pack_release_items i WHERE i.release_id=? ORDER BY position`, x.id)
	if e != nil {
		return nil, e
	}
	outcome, note := autoCheck(purpose, body, config, len(items))
	hasTarget := false
	for _, i := range items {
		kind, state, raw := "none", "skipped", "null"
		var completed any = now
		if i["raw"] != nil {
			raw = i["raw"].(string)
			t := target(decodeMap(raw))
			if t == nil {
				return nil, core.Invalid("安装资料格式不合法。")
			}
			hasTarget = true
			kind, state, completed = text(t["kind"]), "pending", nil
		}
		if _, e = tx.Exec(`INSERT INTO plugin_install_checks(id,release_item_id,target_fingerprint,check_sequence,target_kind,state,requested_at,completed_at) VALUES(?,?,?,?,?,?,?,?)`, core.ID(), i["id"], core.Digest(raw), i["seq"], kind, state, now, completed); e != nil {
			return nil, e
		}
	}
	if outcome == "pass" && hasTarget {
		outcome = "verifying"
	}
	status, key, detail := "pending", "pack_verifying:", "你的整合包版本已提交，自动检查通过，正在核验安装资料（npm / GitHub），完成后会再次通知你。"
	switch outcome {
	case "pass":
		if _, e = tx.Exec(`UPDATE plugin_pack_releases SET submitted_at=? WHERE id=?`, now, x.id); e != nil {
			return nil, e
		}
		n, e := publish(tx, x)
		return M{"outcome": "pass", "reviewStatus": "published", "releaseNumber": n}, e
	case "needs_info":
		status, key, detail = "rejected", "pack_auto_needs_info:", "你的整合包版本未通过自动检查："+note
	case "manual":
		key, detail = "pack_auto_manual:", "你的整合包版本已提交，需要人工审核（"+note+"），请耐心等待。"
	}
	if _, e = tx.Exec(`UPDATE plugin_pack_releases SET review_status=?,review_note=?,auto_check_result=?,submitted_at=? WHERE id=?`, status, nullable(note), outcome, now, x.id); e != nil {
		return nil, e
	}
	out := M{"outcome": outcome, "reviewStatus": status}
	if note != "" {
		out["note"] = note
	}
	return out, notify(tx, x, systemID, key+x.id+":"+strconv.FormatInt(now, 10), detail)
}

func moderate(r *request, tx *sql.Tx, b M) (M, error) {
	action, note := text(b["action"]), text(b["note"])
	if action != "approve" && action != "reject" {
		return nil, invalid("action", "action 必须是 approve 或 reject。")
	}
	x, e := lookup(tx, r.Param("releaseId"))
	if e != nil {
		return nil, e
	}
	if x.status != "pending" {
		return nil, core.Conflict("只有待审核版本可以审核。")
	}
	if action == "approve" {
		n, e := publish(tx, x)
		if e != nil {
			return nil, e
		}
		if e = audit(r, tx, "pack.release.approve", "pack_approve:"+x.id, "pack_release", x.id, M{"review_status": "published", "release_number": n}, M{"release_number": n}, "管理员审核通过并发布整合包版本"); e != nil {
			return nil, e
		}
		return M{"releaseNumber": n}, notify(tx, x, r.UserID, "pack_approved:"+x.id, fmt.Sprintf("你的整合包版本已通过审核并发布（第 %d 版）。", n))
	}
	if _, e = tx.Exec(`UPDATE plugin_pack_releases SET review_status='rejected',review_note=? WHERE id=?`, nullable(note), x.id); e != nil {
		return nil, e
	}
	suffix := x.id + ":" + core.ID()
	if e = audit(r, tx, "pack.release.reject", "pack_reject:"+suffix, "pack_release", x.id, M{"review_status": "rejected"}, M{"review_note": nullable(note)}, fallback(note, "管理员拒绝整合包版本，未填写具体原因")); e != nil {
		return nil, e
	}
	return M{"ok": true}, notify(tx, x, r.UserID, "pack_rejected:"+suffix, "你的整合包版本未通过审核："+fallback(note, "请补充资料后重新提交。"))
}

func appeal(r *request, tx *sql.Tx, b M) (M, error) {
	msg := text(b["message"])
	if n := length(msg); n < 5 || n > 2000 {
		return nil, invalid("message", "申诉说明需为 5–2000 字。")
	}
	x, e := owned(r, tx)
	if e != nil {
		return nil, e
	}
	if x.status != "rejected" && x.status != "pending" {
		return nil, core.Conflict("仅已退回或待审核版本可申诉。")
	}
	var exists bool
	if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM plugin_pack_appeals WHERE release_id=? AND state='pending')`, x.id).Scan(&exists); e != nil {
		return nil, e
	}
	if exists {
		return nil, core.Conflict("这个版本已有待处理的复核申请。")
	}
	id := core.ID()
	_, e = tx.Exec(`INSERT INTO plugin_pack_appeals(id,release_id,author_id,message,snapshot_auto_check,snapshot_note,state,created_at) VALUES(?,?,?,?,?,?,'pending',?)`, id, x.id, r.UserID, msg, x.auto, x.note, core.Now())
	return M{"appealId": id}, e
}
func appeals(r *request) (any, error) {
	x, e := lookup(r.DB, r.Param("releaseId"))
	if e != nil {
		return nil, e
	}
	if x.author != r.UserID && r.Role != "admin" {
		return nil, core.Forbidden()
	}
	return list(rows(r.DB, `SELECT id AS appealId,message,state,resolution_note AS resolutionNote,created_at AS createdAt,resolved_at AS resolvedAt FROM plugin_pack_appeals WHERE release_id=? ORDER BY created_at DESC,id DESC`, x.id))
}
func pendingAppeals(r *request) (any, error) {
	return list(rows(r.DB, `SELECT a.id AS appealId,a.release_id AS releaseId,l.pack_id AS packId,l.title,u.nickname AS authorNickname,a.message,a.snapshot_auto_check AS snapshotAutoCheck,a.snapshot_note AS snapshotNote,a.created_at AS createdAt FROM plugin_pack_appeals a JOIN plugin_pack_releases l ON l.id=a.release_id JOIN users u ON u.id=a.author_id WHERE a.state='pending' ORDER BY a.created_at,a.id`))
}
func resolve(r *request, tx *sql.Tx, b M) (M, error) {
	id, decision, note := r.Param("appealId"), text(b["decision"]), text(b["note"])
	if decision != "overturn" && decision != "uphold" {
		return nil, invalid("decision", "decision 必须是 overturn 或 uphold。")
	}
	if decision == "uphold" && note == "" {
		return nil, invalid("note", "维持原判需要写明理由。")
	}
	var rid, state string
	if e := tx.QueryRow(`SELECT release_id,state FROM plugin_pack_appeals WHERE id=?`, id).Scan(&rid, &state); e != nil {
		return nil, missing(e)
	}
	if state != "pending" {
		return nil, core.Conflict("这条复核申请已处理过了。")
	}
	x, e := lookup(tx, rid)
	if e != nil {
		return nil, e
	}
	state = "upheld"
	detail := "复核结果：维持原判。" + note
	changes, out := M{"note": nullable(note)}, M{}
	if decision == "overturn" {
		if x.status != "rejected" && x.status != "pending" {
			return nil, core.Conflict("这个版本的当前状态无法改判发布。")
		}
		n, e := publish(tx, x)
		if e != nil {
			return nil, e
		}
		state = "overturned"
		out["releaseNumber"] = n
		changes["release_number"] = n
		detail = fmt.Sprintf("复核结果：改判成立，版本已发布（第 %d 版）。%s", n, note)
	}
	out["state"] = state
	if _, e = tx.Exec(`UPDATE plugin_pack_appeals SET state=?,resolution_note=?,resolved_by=?,resolved_at=? WHERE id=?`, state, nullable(note), r.UserID, core.Now(), id); e != nil {
		return nil, e
	}
	if e = audit(r, tx, "pack.appeal.resolve", "pack_appeal:"+id, "pack_appeal", id, M{"state": state, "release_id": rid}, changes, fallback(note, "管理员改判：申诉成立，版本已发布")); e != nil {
		return nil, e
	}
	return out, notify(tx, x, r.UserID, "pack_appeal_"+state+":"+id, detail)
}
