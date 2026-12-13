package community

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"review/internal/core"
)

const userView = `SELECT u.id AS user_id,u.nickname,u.avatar_url,u.role,u.account_status,u.management_version,u.account_status_version,u.created_at,u.last_login_at,ei.provider_username AS github_login FROM users u LEFT JOIN external_identities ei ON ei.user_id=u.id AND ei.provider='github' `

func usersList(r *request) (any, error) {
	users, e := query(r.DB, userView+`ORDER BY (u.role='admin') DESC,u.created_at,u.id`)
	if e != nil {
		return nil, e
	}
	count := 0
	for _, u := range users {
		if u["role"] == "admin" && u["account_status"] == "active" {
			count++
		}
	}
	return M{"users": users, "active_admin_count": count}, nil
}
func readUser(tx *sql.Tx, id string) (M, error) {
	rows, e := query(tx, userView+`WHERE u.id=?`, id)
	if e != nil {
		return nil, e
	}
	if len(rows) == 0 {
		return nil, missing("目标用户不存在。")
	}
	return rows[0], nil
}
func snapshotUser(u M) M {
	return M{"userId": u["user_id"], "nickname": u["nickname"], "avatarUrl": u["avatar_url"], "githubLogin": u["github_login"], "role": u["role"], "accountStatus": u["account_status"], "managementVersion": u["management_version"], "accountStatusVersion": u["account_status_version"], "createdAt": u["created_at"], "lastLoginAt": u["last_login_at"]}
}
func userChange(r *request) (any, error) {
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	key, reason, target := text(b["request_key"]), trim(b["reason"]), r.Param("userId")
	if trim(key) == "" {
		return nil, field("缺少请求标识。", "request_key", "必填且不能为纯空白。")
	}
	var name, column, version, value, label, versionLabel string
	switch b["action"] {
	case "set_role":
		name, column, version, value, label, versionLabel = "role", "role", "management_version", text(b["role"]), "角色", "管理版本"
		if value != "admin" && value != "user" {
			return nil, field("角色只能是 admin 或 user。", "role", "取值不合法。")
		}
		if reason == "" {
			reason = "撤销管理员权限。"
			if value == "admin" {
				reason = "授予管理员权限。"
			}
		}
	case "set_status":
		name, column, version, value, label, versionLabel = "status", "account_status", "account_status_version", text(b["account_status"]), "账户状态", "账户状态版本"
		if value != "active" && value != "disabled" {
			return nil, field("账户状态只能是 active 或 disabled。", "account_status", "取值不合法。")
		}
		if reason == "" {
			return nil, field("必须填写变更原因。", "reason", "必填且不能为纯空白。")
		}
	default:
		return nil, field("action 必须是 set_role 或 set_status。", "action", "取值不合法。")
	}
	expected, ok := integer(b["expected_"+version])
	if !ok || expected < 0 {
		return nil, field("缺少预期"+versionLabel+"。", "expected_"+version, "必须是非负整数。")
	}
	action := "identity.set_user_" + name
	// Keep the canonical, sorted string keys used by existing audit receipts.
	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if e := enc.Encode(M{"action_type": action, "actor_user_id": r.UserID, "target_user_id": target, name: value, "reason": reason}); e != nil {
		return nil, e
	}
	digest := core.Digest(strings.TrimSuffix(buf.String(), "\n"))
	return transaction(r, func(tx *sql.Tx) (any, error) {
		var active bool
		if e := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND role='admin' AND account_status='active')`, r.UserID).Scan(&active); e != nil {
			return nil, e
		}
		if !active {
			return nil, core.Forbidden()
		}
		var receipt string
		var revoked int64
		e := tx.QueryRow(`SELECT changes FROM operation_records WHERE action_type=? AND operation_key=?`, action, key).Scan(&receipt)
		replayed := e == nil
		if replayed {
			var old M
			if json.Unmarshal([]byte(receipt), &old) != nil || old["request_digest"] != digest {
				return nil, core.Fail(409, "request_key_reused", "同一请求标识已用于另一次"+label+"变更。")
			}
			revoked, _ = integer(old["revoked_sessions"])
		} else if !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		u, e := readUser(tx, target)
		if e != nil {
			return nil, e
		}
		out := M{"user": u, "changed": replayed, "replayed": replayed, "revoked_sessions": revoked}
		if replayed {
			return out, nil
		}
		if u[version] != expected {
			msg := "账户状态已被其他操作改变，请刷新后重试。"
			if name == "role" {
				msg = "用户角色已被其他操作改变，请刷新后重试。"
			}
			return nil, conflict(msg, M{"user_id": target, "current_" + version: u[version], "expected_" + version: expected})
		}
		if u[column] == value {
			return out, nil
		}
		nickname := text(u["nickname"])
		if value == "admin" && u["account_status"] != "active" {
			return nil, &core.Error{Status: 403, Code: "forbidden", Message: "拒绝执行：" + nickname + " 的账户状态是「已禁用」，不能授予管理员。请先恢复该账户。", Context: M{"guard": "disabled_account", "target_user_id": target}}
		}
		if u["role"] == "admin" && (value == "disabled" || value == "user") {
			var count int
			if e = tx.QueryRow(`SELECT count(*) FROM users WHERE role='admin' AND account_status='active' AND id<>?`, target).Scan(&count); e != nil {
				return nil, e
			}
			if count == 0 {
				msg := "撤销后没人能审核内容。请先指定另一名管理员。"
				if value == "disabled" {
					msg = "禁用后没人能审核内容。请先指定或恢复另一名管理员。"
				}
				return nil, &core.Error{Status: 403, Code: "forbidden", Message: "拒绝执行：" + nickname + " 是最后一个可用管理员，" + msg, Context: M{"guard": "last_active_admin", "remaining_active_admins": 0}}
			}
		}
		now := core.Now()
		res, e := tx.Exec(`UPDATE users SET `+column+`=?,`+version+`=? ,updated_at=? WHERE id=? AND `+version+`=?`, value, expected+1, now, target, expected)
		if e != nil {
			return nil, e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return nil, e
		}
		if n != 1 {
			return nil, conflict(label+"并发更新冲突，请刷新后重试。", M{"user_id": target, "expected_" + version: expected})
		}
		if value == "disabled" {
			res, e = tx.Exec(`UPDATE user_sessions SET revoked_at=? WHERE user_id=? AND revoked_at IS NULL`, now, target)
			if e != nil {
				return nil, e
			}
			revoked, e = res.RowsAffected()
			if e != nil {
				return nil, e
			}
		}
		changes := M{"request_digest": digest, "from_" + name: u[column], "to_" + name: value, version + "_before": expected, version + "_after": expected + 1}
		if name == "status" {
			changes["reason"] = reason
			changes["revoked_sessions"] = revoked
		}
		if e = record(tx, now, action, key, "admin", r.UserID, "user", target, snapshotUser(u), changes, reason); e != nil {
			return nil, e
		}
		out["user"], e = readUser(tx, target)
		out["changed"] = true
		out["revoked_sessions"] = revoked
		return out, e
	})
}

func operations(r *request) (any, error) {
	const size = 30
	p := pageNumber(r)
	args := []any{}
	from := ` FROM operation_records o LEFT JOIN users u ON u.id=o.actor_user_id WHERE 1=1`
	cols := `SELECT o.id,o.action_type,o.actor_kind,o.actor_user_id,u.nickname AS actor_nickname,o.target_type,o.target_id,o.reason,o.changes,o.created_at`
	if r.Query("view") == "decisions" {
		cols = `SELECT o.id,o.submission_id,o.stage,o.result,o.actor_kind,o.reason,o.created_at,u.nickname AS actor_nickname,v.review_id,v.title,s.processing_state`
		from = ` FROM content_moderation_records o LEFT JOIN users u ON u.id=o.actor_user_id JOIN content_submissions s ON s.id=o.submission_id LEFT JOIN review_revisions v ON v.id=s.review_revision_id`
	} else {
		if action := trim(r.Query("action")); action != "" {
			from += ` AND o.action_type=?`
			args = append(args, action)
		}
		if actor := trim(r.Query("actor")); actor == "system" {
			from += ` AND o.actor_user_id IS NULL`
		} else if actor != "" {
			from += ` AND o.actor_user_id=?`
			args = append(args, actor)
		}
	}
	var total int
	if e := r.DB.QueryRow(`SELECT count(*)`+from, args...).Scan(&total); e != nil {
		return nil, e
	}
	rows, e := query(r.DB, cols+from+` ORDER BY o.created_at DESC,o.id DESC LIMIT ? OFFSET ?`, append(args, size, (p-1)*size)...)
	if e != nil {
		return nil, e
	}
	out := page(rows, total, p, size)
	out["actors"], e = query(r.DB, `SELECT o.actor_user_id,u.nickname,count(*) AS c FROM operation_records o LEFT JOIN users u ON u.id=o.actor_user_id GROUP BY o.actor_user_id ORDER BY c DESC,o.actor_user_id`)
	if e != nil {
		return nil, e
	}
	out["actionTypes"], e = query(r.DB, `SELECT action_type AS type,count(*) AS count FROM operation_records GROUP BY action_type ORDER BY count DESC,action_type`)
	return out, e
}
