package catalog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"review/internal/core"
	"strings"
)

const correctionBucket = "rate_limits.corrections_per_hour"

var referenceFormat = regexp.MustCompile(`(?i)^https?://`)
var labels = map[string]string{"display_name": "展示名", "description": "简介"}

// Field order is significant: historical duplicate detection compares JSON text.
type proposal struct {
	Name        string `json:"display_name,omitempty"`
	Description string `json:"description,omitempty"`
}

func parseProposed(raw M) (proposal, error) {
	var p proposal
	if len(raw) == 0 {
		return p, invalid("proposed", "至少要给出一个字段的修正值。")
	}
	for k, val := range raw {
		limit := 2000
		if k == "display_name" {
			limit = 200
		} else if k != "description" {
			return p, invalid(k, "不支持的纠错字段："+k+"。")
		}
		v := text(val)
		if v == "" || length(v) > limit {
			return p, invalid(k, fmt.Sprintf("%s需为 1–%d 个字符。", labels[k], limit))
		}
		if k == "display_name" {
			p.Name = v
		} else {
			p.Description = v
		}
	}
	return p, nil
}
func correct(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	raw, ok := b["proposed"].(M)
	if !ok {
		return nil, invalid("proposed", "proposed 必须是字段到新值的对象。")
	}
	if _, ok = b["description"].(string); !ok {
		return nil, invalid("description", "请说明要纠正什么。")
	}
	return limited(r, correctionBucket, func() (M, bool, error) {
		p, e := parseProposed(raw)
		if e != nil {
			return nil, false, e
		}
		desc, ref := text(b["description"]), text(b["referenceUrl"])
		if desc == "" || length(desc) > 2000 {
			return nil, false, invalid("description", "请说明要纠正什么（1–2000 字）。")
		}
		if ref != "" && (length(ref) > 500 || !referenceFormat.MatchString(ref)) {
			return nil, false, invalid("referenceUrl", "参考链接必须是 http(s) 地址（≤500 字）。")
		}
		plugin := r.Param("pluginId")
		var id string
		created := false
		e = core.Transaction(r, func(tx *sql.Tx) error {
			var exists bool
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM plugins WHERE id=?)`, plugin).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return missing("要纠错的插件不存在。")
			}
			proposed := encode(p)
			err := tx.QueryRow(`SELECT id FROM plugin_correction_requests WHERE plugin_id=? AND submitted_by=? AND proposed=? AND state='open' LIMIT 1`, plugin, r.UserID, proposed).Scan(&id)
			if err != sql.ErrNoRows {
				return err
			}
			id = core.ID()
			created = true
			_, err = tx.Exec(`INSERT INTO plugin_correction_requests(id,plugin_id,submitted_by,proposed,description,reference_url,state,created_at) VALUES (?,?,?,?,?,?,'open',?)`, id, plugin, r.UserID, proposed, desc, nullable(ref), core.Now())
			return err
		})
		return M{"correctionId": id, "created": created}, created, e
	})
}
func corrections(r *core.Request) (any, error) {
	state := r.Query("state")
	if !r.R.URL.Query().Has("state") {
		state = "open"
	}
	switch state {
	case "open", "accepted", "rejected", "all":
	default:
		return nil, invalid("state", "未知的纠错状态。")
	}
	rows, e := query(r.DB, `SELECT c.id AS correctionId,c.plugin_id AS pluginId,c.proposed,c.description,c.reference_url AS referenceUrl,c.state,c.created_at AS createdAt,
 u.nickname AS submittedByNickname,coalesce(p.display_name,r.full_name,'(未知插件)') AS pluginLabel
 FROM plugin_correction_requests c JOIN users u ON u.id=c.submitted_by JOIN plugins p ON p.id=c.plugin_id LEFT JOIN repositories r ON r.id=p.repository_id
 WHERE (?='all' OR c.state=?) ORDER BY c.created_at,c.id LIMIT 50`, state, state)
	if e != nil {
		return nil, e
	}
	for _, m := range rows {
		m["proposed"] = json.RawMessage(m["proposed"].(string))
	}
	return M{"corrections": rows}, nil
}
func handleCorrection(r *core.Request) (any, error) {
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	action, _ := b["action"].(string)
	reason := text(b["reason"])
	if action != "accept" && action != "reject" {
		return nil, invalid("action", "处理动作不合法。")
	}
	if reason == "" {
		return nil, invalid("reason", "处理纠错必须填写原因。")
	}
	id, next := r.Param("correctionId"), action+"ed"
	var notified int64
	err := core.Transaction(r, func(tx *sql.Tx) error {
		var plugin, user, raw, state string
		e := tx.QueryRow(`SELECT plugin_id,submitted_by,proposed,state FROM plugin_correction_requests WHERE id=?`, id).Scan(&plugin, &user, &raw, &state)
		if e == sql.ErrNoRows {
			return missing("纠错请求不存在（可能已被删除）。")
		}
		if e != nil {
			return e
		}
		if state != "open" {
			return &core.Error{Status: 409, Code: "version_conflict", Message: "这条纠错已经处理过了。", Context: M{"state": state}}
		}
		now := core.Now()
		if _, e = tx.Exec(`UPDATE plugin_correction_requests SET state=? WHERE id=?`, next, id); e != nil {
			return e
		}
		if _, e = tx.Exec(`INSERT INTO plugin_correction_handling_records(id,correction_request_id,plugin_id,handled_by,action,reason,created_at) VALUES(?,?,?,?,?,?,?)`, core.ID(), id, plugin, r.UserID, action, reason, now); e != nil {
			return e
		}
		detail := "你提交的资料纠错未被采纳。说明：" + reason
		if action == "accept" {
			var values M
			if e = json.Unmarshal([]byte(raw), &values); e != nil {
				return e
			}
			names := []string{}
			for _, k := range []string{"display_name", "description"} {
				v, ok := values[k]
				if !ok {
					continue
				}
				names = append(names, labels[k])
				if _, e = tx.Exec(`INSERT INTO plugin_field_overrides(id,plugin_id,field_key,value,updated_by,reason,updated_at) VALUES(?,?,?,?,?,?,?)
     ON CONFLICT(plugin_id,field_key) DO UPDATE SET value=excluded.value,updated_by=excluded.updated_by,reason=excluded.reason,updated_at=excluded.updated_at`, core.ID(), plugin, k, v, r.UserID, reason, now); e != nil {
					return e
				}
			}
			detail = "你提交的资料纠错已被采纳：" + strings.Join(names, "、") + "已按建议修正。说明：" + reason
		}
		if user == r.UserID {
			return nil
		}
		res, e := tx.Exec(`INSERT INTO notifications(id,recipient_id,kind,actor_id,deduplication_key,detail,created_at) VALUES(?,?,'moderation_result',?,?,?,?) ON CONFLICT(deduplication_key) DO NOTHING`, core.ID(), user, r.UserID, "correction_result:"+id+":"+user+":"+action, detail, now)
		if e != nil {
			return e
		}
		notified, e = res.RowsAffected()
		return e
	})
	return M{"state": next, "action": action, "notified": notified}, err
}
func revert(r *core.Request) (any, error) {
	field := r.Param("fieldKey")
	if labels[field] == "" {
		return nil, invalid("fieldKey", "字段不在白名单内。")
	}
	res, err := r.DB.Exec(`DELETE FROM plugin_field_overrides WHERE plugin_id=? AND field_key=?`, r.Param("pluginId"), field)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, missing("该字段当前没有管理员修正。")
	}
	return M{"reverted": true}, nil
}
