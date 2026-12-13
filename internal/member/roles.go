package member

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"review/internal/core"
)

const day int64 = 86400000

type roleSpec struct{ kind, label, evidence, reason, missing, button, progress, countSQL string }

var roleSpecs = []roleSpec{
	{"reviewer", "测评员", "reviewCount", "还没有已发布的测评（草稿、待审、被驳回、已撤回的都不算）。", "还差一篇已发布的测评", "去写测评", "已有 %d 篇已发布的测评", `SELECT count(*) FROM reviews r JOIN content_entities ce ON ce.id=r.id WHERE ce.author_id=? AND r.published_revision_id IS NOT NULL AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL`},
	{"developer", "开发者", "verifiedPluginCount", "还没有已验证归属的插件，先去「我的插件」认领一个。", "还差一个已验证归属的插件", "去认领插件", "已有 %d 个已验证归属的插件", `SELECT count(*) FROM plugin_ownerships WHERE user_id=? AND status='verified'`},
}

func roleFor(kind string) (roleSpec, error) {
	for _, s := range roleSpecs {
		if s.kind == kind {
			return s, nil
		}
	}
	return roleSpec{}, invalid("不支持的身份类型。", "roleType", "可选：reviewer / developer")
}
func rolesEnabled(r *core.Request) error {
	open, err := r.App.Enabled("roles.enabled", true)
	if err != nil {
		return err
	}
	if !open {
		return unavailable("身份申请暂未开放。")
	}
	return nil
}
func numberSetting(db queryer, key string, fallback, low, high int64) (int64, error) {
	var raw string
	err := db.QueryRow(`SELECT value FROM site_settings WHERE key=?`, key).Scan(&raw)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	if err != nil {
		return 0, err
	}
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return fallback, nil
	}
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case string:
		if strings.TrimSpace(x) != "" {
			n, err = strconv.ParseFloat(strings.TrimSpace(x), 64)
		}
	case bool:
		if x {
			n = 1
		}
	case nil:
	default:
		return fallback, nil
	}
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return fallback, nil
	}
	return int64(min(max(n, float64(low)), float64(high))), nil
}

type roleState struct {
	spec              roleSpec
	count             int
	held              bool
	pending, rejected string
	note              string
	until, remaining  int64
}

func (s roleSpec) state(db queryer, user string, days, now int64) (roleState, error) {
	v := roleState{spec: s}
	var rejectedAt, latestAt int64
	err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM user_roles WHERE user_id=?1 AND role_type=?2 AND status='active'),
 coalesce((SELECT id FROM role_applications WHERE user_id=?1 AND role_type=?2 AND status='pending'),''),
 coalesce((SELECT max(reviewed_at) FROM role_applications WHERE user_id=?1 AND role_type=?2 AND status='rejected'),0),
 coalesce(last.id,''),coalesce(last.review_note,''),coalesce(last.reviewed_at,0)
 FROM (SELECT 1) LEFT JOIN role_applications last ON last.id=(SELECT id FROM role_applications
 WHERE user_id=?1 AND role_type=?2 AND status='rejected' ORDER BY created_at DESC,id DESC LIMIT 1)`, user, s.kind).Scan(&v.held, &v.pending, &latestAt, &v.rejected, &v.note, &rejectedAt)
	if err != nil {
		return v, err
	}
	if v.rejected != "" {
		if end := latestAt + days*day; end > now {
			v.until = end
		}
		if end := rejectedAt + days*day; end > now {
			v.remaining = (end - now + day - 1) / day
		}
	}
	err = db.QueryRow(s.countSQL, user).Scan(&v.count)
	return v, err
}
func (v roleState) summary() M {
	m := M{"roleType": v.spec.kind, "eligible": v.count > 0, "count": v.count, "reason": nil, "held": v.held, "pendingApplicationId": optional(v.pending), "cooldownUntil": nil, "lastRejectedApplicationId": optional(v.rejected)}
	if v.count == 0 {
		m["reason"] = v.spec.reason
	}
	if v.until != 0 {
		m["cooldownUntil"] = v.until
	}
	return m
}
func (v roleState) action() M {
	s := v.spec
	progress := s.missing
	if v.count > 0 {
		progress = fmt.Sprintf(s.progress, v.count)
	}
	m := M{"type": s.kind, "state": "ineligible", "buttonLabel": "申请", "disabled": true, "progressText": progress, "statusText": "", "canWithdraw": false, "pendingApplicationId": nil, "rejectionNote": nil, "remainingDays": 0, "qualified": v.count > 0}
	switch {
	case v.held:
		m["state"], m["buttonLabel"], m["statusText"] = "held", "", "已是"+s.label+"，无需申请"
	case v.pending != "":
		m["state"], m["buttonLabel"], m["statusText"] = "pending", "", "审核中"
		m["canWithdraw"], m["pendingApplicationId"] = true, v.pending
	case v.remaining > 0:
		reason := strings.TrimSpace(v.note)
		m["state"], m["rejectionNote"], m["remainingDays"] = "cooldown", optional(reason), v.remaining
		if reason != "" {
			reason = "：" + reason
		}
		m["statusText"] = fmt.Sprintf("上次申请被驳回%s（%d 天后可再次申请）", reason, v.remaining)
	case v.count == 0:
		m["buttonLabel"] = s.button
	default:
		m["state"], m["disabled"] = "eligible", false
	}
	return m
}
func myRoles(r *core.Request) (any, error) {
	if err := rolesEnabled(r); err != nil {
		return nil, err
	}
	if r.UserID == "" {
		return M{"authenticated": false, "enabled": true, "roles": []M{}, "applications": []M{}, "eligibility": nil, "cooldownDays": 0, "panel": nil}, nil
	}
	var out M
	err := core.Transaction(r, func(tx *sql.Tx) error {
		days, err := numberSetting(tx, "roles.application_cooldown_days", 30, 0, 365)
		if err != nil {
			return err
		}
		roles, err := list(tx, `SELECT role_type AS roleType,granted_at AS grantedAt FROM user_roles WHERE user_id=? AND status='active' ORDER BY role_type`, r.UserID)
		if err != nil {
			return err
		}
		summaries, actions, labels := []M{}, []M{}, []string{}
		eligibility := M{}
		cooling := 0
		now := core.Now()
		for _, s := range roleSpecs {
			state, err := s.state(tx, r.UserID, days, now)
			if err != nil {
				return err
			}
			eligibility[s.kind] = M{"count": state.count, "required": 1}
			summaries = append(summaries, state.summary())
			action := state.action()
			actions = append(actions, action)
			if state.held {
				labels = append(labels, s.label)
			}
			if action["state"] == "cooldown" {
				cooling++
			}
		}
		out = M{"authenticated": true, "enabled": true, "roles": roles, "applications": summaries, "eligibility": eligibility, "cooldownDays": days, "panel": M{"actions": actions, "heldLabels": labels, "coolingDownCount": cooling}}
		return nil
	})
	return out, err
}
