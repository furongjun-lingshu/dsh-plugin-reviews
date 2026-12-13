package member

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"review/internal/core"
)

const applicationColumns = `t.id,t.user_id AS userId,t.role_type AS roleType,t.status,t.evidence,t.note,t.reviewer_id AS reviewerId,t.review_note AS reviewNote,t.created_at AS createdAt,t.reviewed_at AS reviewedAt`

func applications(db queryer, query, arg string) ([]M, error) {
	rows, err := list(db, "SELECT "+applicationColumns+query, arg)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var evidence any
		if json.Unmarshal([]byte(text(row["evidence"])), &evidence) != nil {
			evidence = nil
		}
		row["evidence"] = evidence
	}
	return rows, nil
}
func application(db queryer, id string) (M, error) {
	rows, err := applications(db, ` FROM role_applications t WHERE t.id=?`, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, unavailable("申请不存在。")
	}
	return rows[0], nil
}
func applicationQueue(r *core.Request) (any, error) {
	status := r.Query("status")
	order := "DESC"
	switch status {
	case "all", "approved", "rejected", "withdrawn":
	default:
		status = "pending"
		order = "ASC"
	}
	items, err := applications(r.DB, `,u.nickname AS userNickname FROM role_applications t JOIN users u ON u.id=t.user_id WHERE ?1='all' OR t.status=?1 ORDER BY t.created_at `+order+`,t.id`, status)
	return M{"status": status, "items": items}, err
}

// Reuse rate-limiter-flexible's key and first-use anchored 24h window. Charging
// inside the application transaction refunds all failed submissions by rollback.
func chargeApplication(tx *sql.Tx, user string, now int64) error {
	limit, err := numberSetting(tx, "rate_limits.role_applications_per_day", 3, 1, 20)
	if err != nil {
		return err
	}
	key := "rlflx:role_application:" + user
	var points, expire int64
	err = tx.QueryRow(`SELECT points,coalesce(expire,0) FROM rate_limiter_flexible WHERE key=?`, key).Scan(&points, &expire)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if expire <= now {
		points, expire = 0, now+day
	}
	if points >= limit {
		seconds := (expire - now + 999) / 1000
		return &core.Error{Status: 429, Code: "rate_limited", Message: fmt.Sprintf("操作太频繁：每用户每天最多 3 次身份申请提交，请在 %d 秒后重试。", seconds), Context: M{"action": "role_application", "retry_after_seconds": seconds, "limit": limit, "window_seconds": 86400}}
	}
	_, err = tx.Exec(`INSERT INTO rate_limiter_flexible(key,points,expire) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET points=excluded.points,expire=excluded.expire`, key, points+1, expire)
	return err
}
func apply(r *core.Request) (any, error) {
	if err := rolesEnabled(r); err != nil {
		return nil, err
	}
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	spec, err := roleFor(text(b["roleType"]))
	if err != nil {
		return nil, err
	}
	note := strings.TrimSpace(text(b["note"]))
	var out M
	err = core.Transaction(r, func(tx *sql.Tx) error {
		now := core.Now()
		if err := chargeApplication(tx, r.UserID, now); err != nil {
			return err
		}
		if jsLen(note) > 500 {
			return invalid("申请说明最多 500 字。", "note", "最多 500 字")
		}
		days, err := numberSetting(tx, "roles.application_cooldown_days", 30, 0, 365)
		if err != nil {
			return err
		}
		state, err := spec.state(tx, r.UserID, days, now)
		if err != nil {
			return err
		}
		if state.held {
			return core.Conflict("你已经是" + spec.label + "了，无需重复申请。")
		}
		if state.pending != "" {
			return core.Conflict("已有一条待审核的申请，请等待管理员处理。")
		}
		if state.until > now {
			remaining := (state.until - now + day - 1) / day
			return &core.Error{Status: 429, Code: "rate_limited", Message: fmt.Sprintf("上次申请被驳回，请 %d 天后再申请。", remaining), Context: M{"retryAfterDays": remaining, "cooldownUntil": state.until}}
		}
		if state.count == 0 {
			return invalid("暂时不满足"+spec.label+"的申请条件："+spec.reason, "roleType", spec.reason)
		}
		evidence, err := json.Marshal(M{spec.evidence: state.count})
		if err != nil {
			return err
		}
		id := core.ID()
		_, err = tx.Exec(`INSERT INTO role_applications(id,user_id,role_type,status,evidence,note,created_at) VALUES(?,?,?,'pending',?,?,?)`, id, r.UserID, spec.kind, string(evidence), optional(note), now)
		if err != nil {
			return err
		}
		out, err = application(tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	return r.JSON(201, out)
}
func withdraw(r *core.Request) (any, error) {
	if err := rolesEnabled(r); err != nil {
		return nil, err
	}
	id := r.Param("id")
	var out M
	err := core.Transaction(r, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRow(`SELECT status FROM role_applications WHERE id=? AND user_id=?`, id, r.UserID).Scan(&status)
		if err == sql.ErrNoRows {
			return unavailable("申请不存在。")
		}
		if err != nil {
			return err
		}
		if status != "pending" {
			return core.Conflict("只有待审核的申请可以撤回。")
		}
		if _, err = tx.Exec(`UPDATE role_applications SET status='withdrawn' WHERE id=? AND user_id=?`, id, r.UserID); err != nil {
			return err
		}
		out, err = application(tx, id)
		return err
	})
	return out, err
}
func reviewApplication(r *core.Request) (any, error) {
	d, note, err := decisionInput(r, "approve")
	if err != nil {
		return nil, err
	}
	id := r.Param("applicationId")
	err = core.Transaction(r, func(tx *sql.Tx) error {
		var user, kind, status string
		err := tx.QueryRow(`SELECT user_id,role_type,status FROM role_applications WHERE id=?`, id).Scan(&user, &kind, &status)
		if err == sql.ErrNoRows {
			return unavailable("申请不存在。")
		}
		if err != nil {
			return err
		}
		if status != "pending" {
			return core.Conflict("这条申请已经处理过了。")
		}
		spec, err := roleFor(kind)
		if err != nil {
			return err
		}
		now := core.Now()
		status = "rejected"
		detail := "你的" + spec.label + "身份申请未通过：" + note
		if d == "approve" {
			status = "approved"
			detail = "你的" + spec.label + "身份申请已通过。"
		}
		_, err = tx.Exec(`UPDATE role_applications SET status=?,reviewer_id=?,review_note=?,reviewed_at=? WHERE id=?`, status, r.UserID, optional(note), now, id)
		if err != nil {
			return err
		}
		if d == "approve" {
			// Additional roles never grant base admin privileges. Reactivation clears both revocation columns.
			_, err = tx.Exec(`INSERT INTO user_roles(id,user_id,role_type,status,application_id,granted_by,granted_at) VALUES(?,?,?,'active',?,?,?)
    ON CONFLICT(user_id,role_type) DO UPDATE SET status='active',application_id=excluded.application_id,granted_by=excluded.granted_by,
    granted_at=excluded.granted_at,revoked_by=NULL,revoked_at=NULL`, core.ID(), user, kind, id, r.UserID, now)
			if err != nil {
				return err
			}
		}
		return notify(tx, user, r.UserID, "role_application_result", "role_application:"+id+":"+user+":"+d, detail, "/me/settings", now)
	})
	return M{"applicationId": id, "decision": d}, err
}
