package community

import (
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"

	"review/internal/core"
)

var feedbackKinds = []string{"bug", "feature", "content", "account", "other"}
var statusLabels = map[string]string{"open": "待处理", "acknowledged": "已确认", "fixed": "已修复", "duplicate": "重复", "wontfix": "不修", "unreproducible": "无法复现"}
var actionStatus = map[string]string{"acknowledge": "acknowledged", "fix": "fixed", "duplicate": "duplicate", "wontfix": "wontfix", "unreproducible": "unreproducible", "reopen": "acknowledged"}
var objectPath = regexp.MustCompile(`^/(plugins|reviews|packs)/([A-Za-z0-9_-]{1,64})$`)

func pageContext(url string) (any, any) {
	if url == "" {
		return nil, nil
	}
	if strings.HasPrefix(url, "/plugins?") {
		return "search", nil
	}
	path, _, _ := strings.Cut(url, "?")
	var object any
	if m := objectPath.FindStringSubmatch(path); m != nil {
		object = m[2]
	}
	for _, k := range []string{"plugin", "review", "pack"} {
		base := "/" + k + "s"
		if url == base || strings.HasPrefix(url, base+"/") {
			return k, object
		}
	}
	return "other", nil
}
func feedbackEnabled(r *request) error {
	open, e := r.App.Enabled("feedback.enabled", true)
	if e != nil {
		return e
	}
	if !open {
		return missing("问题反馈暂未开放。")
	}
	return nil
}
func feedbackCreate(r *request) (any, error) {
	if e := feedbackEnabled(r); e != nil {
		return nil, e
	}
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	kind, ok := b["kind"].(string)
	if !ok {
		return nil, field("缺少反馈类型。", "kind", "必填")
	}
	return limitedCreate(r, "feedback", func(tx *sql.Tx, now int64) (string, bool, error) {
		if !slices.Contains(feedbackKinds, kind) {
			return "", false, field("反馈类型不合法。", "kind", strings.Join(feedbackKinds, " / "))
		}
		title, body, url, ctx := trim(b["title"]), trim(b["body"]), trim(b["pageUrl"]), text(b["contextJson"])
		if title == "" || length(title) > 120 {
			return "", false, field("标题需 1-120 字。", "title", "必填")
		}
		if body == "" || length(body) > 5000 {
			return "", false, field("详细描述需 1-5000 字。", "body", "必填")
		}
		if length(url) > 1000 {
			return "", false, field("页面地址过长。", "pageUrl", "不超过 1000 字")
		}
		if url != "" && (!strings.HasPrefix(url, "/") || strings.HasPrefix(url, "//")) {
			return "", false, field("页面地址必须是站内路径（以 / 开头）。", "pageUrl", "站内路径")
		}
		if trim(ctx) == "" {
			ctx = ""
		} else if length(ctx) > 2000 {
			return "", false, field("环境信息过长。", "contextJson", "不超过 2000 字")
		} else if !json.Valid([]byte(ctx)) {
			return "", false, field("环境信息不是合法 JSON。", "contextJson", "格式不合法")
		}
		var id string
		e := tx.QueryRow(`SELECT id FROM feedback_tickets WHERE submitted_by=? AND kind=? AND coalesce(page_url,'')=? AND created_at>=? ORDER BY created_at DESC LIMIT 1`, r.UserID, kind, url, now-86400000).Scan(&id)
		if e == nil {
			return id, false, nil
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return "", false, e
		}
		pageKind, object := pageContext(url)
		id = core.ID()
		_, e = tx.Exec(`INSERT INTO feedback_tickets(id,kind,title,body,page_url,page_kind,object_id,context_json,submitted_by,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, kind, title, body, nullable(url), pageKind, object, nullable(ctx), r.UserID, now, now)
		if e != nil {
			return "", false, e
		}
		return id, true, record(tx, now, "feedback.create", "feedback_create:"+id, "user", r.UserID, "feedback_ticket", id, M{"kind": kind, "title": title, "pageUrl": nullable(url)}, M{"status": "open"}, "用户提交问题反馈")
	})
}
func feedbackRead(admin bool) func(*request) (any, error) {
	return func(r *request) (any, error) {
		id := r.Param("ticketId")
		p := pageNumber(r)
		cols := `SELECT t.id,t.kind,t.title,t.body,t.page_url AS pageUrl,t.page_kind AS pageKind,t.object_id AS objectId,t.status,t.duplicate_of AS duplicateOf,t.created_at AS createdAt,t.updated_at AS updatedAt,t.closed_at AS closedAt`
		from := ` FROM feedback_tickets t`
		where := ` WHERE 1=1`
		args := []any{}
		order := ` ORDER BY t.created_at DESC,t.id DESC`
		if !admin {
			if e := feedbackEnabled(r); e != nil {
				return nil, e
			}
			where += ` AND t.submitted_by=?`
			args = append(args, r.UserID)
		} else {
			cols += `,t.context_json AS contextJson,t.submitted_by AS userId,u.nickname`
			from += ` JOIN users u ON u.id=t.submitted_by`
			order = ` ORDER BY t.created_at,t.id`
			if id == "" {
				status, kind := r.Query("status"), r.Query("kind")
				if status != "all" {
					if statusLabels[status] == "" {
						status = "open"
					}
					where += ` AND t.status=?`
					args = append(args, status)
				}
				if slices.Contains(feedbackKinds, kind) {
					where += ` AND t.kind=?`
					args = append(args, kind)
				}
			}
		}
		var total int
		if id != "" {
			where += ` AND t.id=?`
			args = append(args, id)
		} else {
			if e := r.DB.QueryRow(`SELECT count(*)`+from+where, args...).Scan(&total); e != nil {
				return nil, e
			}
			where += order + ` LIMIT 20 OFFSET ?`
			args = append(args, (p-1)*20)
		}
		tickets, e := query(r.DB, cols+from+where, args...)
		if e != nil {
			return nil, e
		}
		if admin {
			for _, t := range tickets {
				t["submittedBy"] = M{"userId": t["userId"], "nickname": t["nickname"]}
				delete(t, "userId")
				delete(t, "nickname")
			}
		}
		if id == "" {
			return page(tickets, total, p, 20), nil
		}
		if len(tickets) == 0 {
			return nil, missing("这条反馈不存在。")
		}
		records, e := query(r.DB, `SELECT h.id,h.action,h.reason,h.reply_text AS replyText,h.created_at AS createdAt,u.id AS userId,u.nickname FROM feedback_handling_records h JOIN users u ON u.id=h.handled_by WHERE h.ticket_id=? ORDER BY h.created_at,h.id`, id)
		if e != nil {
			return nil, e
		}
		for _, h := range records {
			h["handledBy"] = M{"userId": h["userId"], "nickname": h["nickname"]}
			delete(h, "userId")
			delete(h, "nickname")
		}
		tickets[0]["records"] = records
		return tickets[0], nil
	}
}
func terminal(status string) bool { return status != "open" && status != "acknowledged" }
func checkDuplicate(tx *sql.Tx, id, target string) error {
	if id == target {
		return field("不能把一条反馈标成它自己的重复。", "duplicateOf", "不能自指")
	}
	var exists, cycle bool
	// UNION distinct terminates even if a legacy chain already has a cycle.
	e := tx.QueryRow(`WITH RECURSIVE chain(id,dup) AS (SELECT id,duplicate_of FROM feedback_tickets WHERE id=? UNION SELECT t.id,t.duplicate_of FROM feedback_tickets t JOIN chain c ON c.dup=t.id) SELECT EXISTS(SELECT 1 FROM chain),EXISTS(SELECT 1 FROM chain WHERE id=?)`, target, id).Scan(&exists, &cycle)
	if e != nil {
		return e
	}
	if !exists {
		return field("所指的反馈不存在。", "duplicateOf", "未知票")
	}
	if cycle {
		return field("这会形成重复环。", "duplicateOf", "成环")
	}
	return nil
}
func feedbackHandle(r *request) (any, error) {
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	id := r.Param("ticketId")
	action, ok := b["action"].(string)
	if !ok {
		return nil, field("缺少处理动作。", "action", "必填")
	}
	next := actionStatus[action]
	if next == "" {
		return nil, field("处理动作不合法。", "action", "acknowledge / fix / duplicate / wontfix / unreproducible / reopen")
	}
	reason, reply := trim(b["reason"]), trim(b["replyText"])
	if reason == "" || length(reason) > 1000 {
		return nil, field("处理必须写明理由（1-1000 字）。", "reason", "必填")
	}
	if length(reply) > 2000 {
		return nil, field("回复过长。", "replyText", "不超过 2000 字")
	}
	dup := ""
	if action == "duplicate" {
		dup = trim(b["duplicateOf"])
		if dup == "" {
			return nil, field("标记重复时必须指出是哪一条。", "duplicateOf", "必填")
		}
	}
	return transaction(r, func(tx *sql.Tx) (any, error) {
		var prev, owner string
		e := tx.QueryRow(`SELECT status,submitted_by FROM feedback_tickets WHERE id=?`, id).Scan(&prev, &owner)
		if errors.Is(e, sql.ErrNoRows) {
			return nil, missing("这条反馈不存在。")
		}
		if e != nil {
			return nil, e
		}
		if terminal(prev) && action != "reopen" {
			return nil, conflict("这条反馈已经是终态，如需重新打开请用「重新打开」。", M{"status": prev})
		}
		if !terminal(prev) && action == "reopen" {
			return nil, conflict("这条反馈还在处理中，不需要重新打开。", M{"status": prev})
		}
		if dup != "" {
			if e = checkDuplicate(tx, id, dup); e != nil {
				return nil, e
			}
		}
		now := core.Now()
		var closed any
		if terminal(next) {
			closed = now
		}
		if _, e = tx.Exec(`UPDATE feedback_tickets SET status=?,duplicate_of=?,closed_at=?,updated_at=? WHERE id=?`, next, nullable(dup), closed, now, id); e != nil {
			return nil, e
		}
		rid := core.ID()
		if _, e = tx.Exec(`INSERT INTO feedback_handling_records(id,ticket_id,handled_by,action,reason,reply_text,created_at) VALUES(?,?,?,?,?,?,?)`, rid, id, r.UserID, action, reason, nullable(reply), now); e != nil {
			return nil, e
		}
		if e = record(tx, now, "feedback.handle", "feedback_handle:"+rid, "admin", r.UserID, "feedback_ticket", id, M{"status": prev}, M{"status": next, "action": action}, reason); e != nil {
			return nil, e
		}
		if reply == "" {
			reply = reason
		}
		sent, e := notify(tx, now, "feedback_result", owner, r.UserID, "feedback:"+id+":"+rid, statusLabels[next]+"："+reply, "/feedback/"+id, nil)
		if e != nil {
			return nil, e
		}
		if sent > 0 {
			_, e = tx.Exec(`UPDATE feedback_handling_records SET notified=1 WHERE id=?`, rid)
		}
		return M{"status": next, "notified": sent > 0}, e
	})
}
