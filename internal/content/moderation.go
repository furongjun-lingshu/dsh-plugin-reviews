package content

import (
	"database/sql"
	"encoding/json"
	"os"
	"review/internal/core"
	"strings"
)

func submissions(r *request) (any, error) {
	state := r.Query("state")
	if !r.R.URL.Query().Has("state") {
		state = "manual_review"
	}
	switch state {
	case "pending", "checking", "needs_changes", "manual_review", "approved", "published", "ineligible":
	default:
		return nil, field("state", "未知的处理阶段。")
	}
	rows, e := r.DB.Query(`SELECT s.id,s.submission_type,s.processing_state,s.state_version,s.submitted_at,u.nickname,v.title FROM content_submissions s JOIN users u ON u.id=s.submitted_by LEFT JOIN review_revisions v ON v.id=s.review_revision_id WHERE s.processing_state=? ORDER BY s.submitted_at ASC,s.id ASC`, state)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	items := []M{}
	for rows.Next() {
		var id, typ, current, nick string
		var title *string
		var ver, at int64
		if e = rows.Scan(&id, &typ, &current, &ver, &at, &nick, &title); e != nil {
			return nil, e
		}
		items = append(items, M{"submissionId": id, "submissionType": typ, "processingState": current, "stateVersion": ver, "submittedAt": iso(&at), "submitterNickname": nick, "reviewTitle": title})
	}
	return M{"items": items, "total": len(items)}, rows.Err()
}

type submission struct {
	id, kind, state, rev string
	ver                  int64
}

func loadSubmission(tx *sql.Tx, id string) (submission, error) {
	s := submission{id: id}
	e := tx.QueryRow(`SELECT submission_type,processing_state,COALESCE(review_revision_id,comment_revision_id),state_version FROM content_submissions WHERE id=?`, id).Scan(&s.kind, &s.state, &s.rev, &s.ver)
	return s, e
}
func (s *submission) transition(tx *sql.Tx, to string, now int64) error {
	res, e := tx.Exec(`UPDATE content_submissions SET processing_state=?,state_version=state_version+1,updated_at=? WHERE id=? AND state_version=?`, to, now, s.id, s.ver)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return core.Conflict("提交状态并发更新冲突。")
	}
	s.ver++
	s.state = to
	return nil
}
func (s submission) queuePublish(tx *sql.Tx, by any, now int64) (string, error) {
	typ := "review_publish"
	if s.kind == "comment_revision" {
		typ = "comment_publish"
	}
	return enqueue(tx, typ, s.id, by, typ, M{"submission_id": s.id}, now)
}
func (s submission) record(tx *sql.Tx, key, stage, result, reason string, user, task any, evidence M, now int64) error {
	kind := "system"
	if user != nil {
		kind = "admin"
	}
	res, e := tx.Exec(`INSERT INTO content_moderation_records(id,submission_id,operation_key,stage,result,actor_kind,actor_user_id,task_id,reason,evidence,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(submission_id,operation_key) DO NOTHING`, core.ID(), s.id, key, stage, result, kind, user, task, reason, encode(evidence), now)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e == nil && n == 0 {
		return reused()
	}
	return e
}
func decide(r *request) (any, error) {
	b, e := bind(r)
	if e != nil {
		return nil, e
	}
	decision, reason, key := text(b["decision"]), text(b["reason"]), text(b["requestKey"])
	if decision != "approve" && decision != "needs_changes" {
		return nil, field("decision", "决定只能是通过或需修改。")
	}
	if blank(reason) {
		return nil, field("reason", "必须填写处理原因。")
	}
	expected, ok := integer(b["expectedStateVersion"])
	if !ok {
		return nil, field("expectedStateVersion", "缺少预期提交版本。")
	}
	if blank(key) {
		return nil, field("requestKey", "缺少请求标识。")
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		s, e := loadSubmission(tx, r.Param("submissionId"))
		if e != nil {
			return nil, missing(e)
		}
		if s.ver != expected || s.state == "published" || s.state == "ineligible" {
			return nil, stale("提交状态已被其他操作改变，请刷新后重试。", M{"submission_id": s.id, "current_state_version": s.ver})
		}
		now := core.Now()
		to, result := "needs_changes", "needs_changes"
		detail := "你的评测需要修改后才能发布：" + trim(reason)
		if decision == "approve" {
			to, result = "approved", "pass"
			detail = "你的评测已通过审核，正在发布。"
		}
		if e = s.record(tx, key, "manual_review", result, reason, r.UserID, nil, M{"decision": decision, "actor_user_id": r.UserID}, now); e != nil {
			return nil, e
		}
		if e = s.transition(tx, to, now); e != nil {
			return nil, e
		}
		if s.kind == "review_revision" {
			_, e = tx.Exec(`INSERT INTO notifications(id,recipient_id,kind,actor_id,content_entity_id,deduplication_key,detail,created_at) SELECT ?,ce.author_id,'moderation_result',?,ce.id,?,?,? FROM review_revisions v JOIN content_entities ce ON ce.id=v.review_id WHERE v.id=? AND ce.author_id<>? ON CONFLICT(deduplication_key) DO NOTHING`, core.ID(), r.UserID, "review_decision:"+s.id+":"+key, detail, now, s.rev, r.UserID)
			if e != nil {
				return nil, e
			}
		}
		var task any
		if to == "approved" {
			task, e = s.queuePublish(tx, r.UserID, now)
			if e != nil {
				return nil, e
			}
		}
		return M{"state": to, "publishTaskId": task, "publishQueued": task != nil}, nil
	})
}

func resolved(raw string) bool {
	var obj M
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return false
	}
	return obj["kind"] == "unknown" || obj["kind"] == "known" && !blank(obj["value"])
}
func basicPass(title, body string) bool {
	if units(trim(body)) < 20 {
		return false
	}
	s := strings.ToLower(title + "\n" + body)
	for _, word := range []string{"buy-cheap-followers", "free-crypto-giveaway", "viagra-online"} {
		if strings.Contains(s, word) {
			return false
		}
	}
	compact := strings.Map(func(c rune) rune {
		if whitespace(c) {
			return -1
		}
		return c
	}, body)
	length := units(compact)
	if length < 20 {
		return true
	}
	counts := map[rune]int{}
	for _, c := range compact {
		counts[c]++
		if 10*counts[c] > 7*length {
			return false
		}
	}
	return true
}
func (s submission) check(tx *sql.Tx, task string, now int64) error {
	// A redelivered check must not undo a manual decision or a publication.
	switch s.state {
	case "approved":
		_, e := s.queuePublish(tx, nil, now)
		return e
	case "pending", "checking":
	default:
		return nil
	}
	var title, body string
	var fields []M
	var paths []string
	add := func(path, msg string) {
		paths = append(paths, path)
		fields = append(fields, M{"path": path, "message": msg})
	}
	if s.kind == "review_revision" {
		var plugin, pv, dv string
		if e := tx.QueryRow(`SELECT title,body_markdown,plugin_id,plugin_version,dsh_version FROM review_revisions WHERE id=?`, s.rev).Scan(&title, &body, &plugin, &pv, &dv); e != nil {
			return e
		}
		if blank(title) {
			add("title", "标题不能为空。")
		}
		if plugin == "" {
			add("plugin_id", "评测必须绑定一个已收录插件。")
		}
		if !resolved(pv) {
			add("plugin_version", `插件版本必须填写具体版本，或明确标记为未知（kind="unknown"）。`)
		}
		if !resolved(dv) {
			add("dsh_version", `DSH 版本必须填写具体版本，或明确标记为未知（kind="unknown"）。`)
		}
	} else if e := tx.QueryRow(`SELECT body FROM comment_revisions WHERE id=?`, s.rev).Scan(&body); e != nil {
		return e
	}
	if len(fields) > 0 {
		if e := s.record(tx, "rule_check:"+task, "rule_check", "needs_changes", "规则校验未通过："+strings.Join(paths, "、"), nil, task, M{"fields": fields}, now); e != nil {
			return e
		}
		return s.transition(tx, "needs_changes", now)
	}
	if s.state != "checking" {
		if e := s.transition(tx, "checking", now); e != nil {
			return e
		}
	}
	to, result, reason := "manual_review", "fault", "外部内容筛查未配置，转人工复核（不自动放行）。"
	ev := M{"source": "content_screen", "decision": "not_configured"}
	if os.Getenv("DSH_REVIEW_CONTENT_SCREEN") == "basic" {
		if basicPass(title, body) {
			to, result, reason = "approved", "pass", "外部内容筛查通过。"
			delete(ev, "decision")
		} else {
			to, result, reason = "needs_changes", "needs_changes", "外部内容筛查判定违规。"
			ev["decision"] = "violation"
		}
	}
	if e := s.record(tx, "content_screen:"+task, "content_screen", result, reason, nil, task, ev, now); e != nil {
		return e
	}
	if e := s.transition(tx, to, now); e != nil {
		return e
	}
	if to == "approved" {
		_, e := s.queuePublish(tx, nil, now)
		return e
	}
	return nil
}
