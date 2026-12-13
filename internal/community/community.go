package community

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"review/internal/core"
)

type M = core.M
type request = core.Request

func Register(a *core.App) {
	a.Handle("GET /api/featured", core.Public, featuredList)
	a.Handle("GET /api/featured/{issue}", core.Public, featuredDetail)
	a.Handle("GET /api/featured/subscription", core.Public, subscription)
	a.Handle("POST /api/featured/subscription", core.User, subscription)
	a.Handle("DELETE /api/featured/subscription", core.User, subscription)
	a.Handle("GET /api/admin/featured", core.Admin, featuredAdminList)
	a.Handle("POST /api/admin/featured", core.Admin, featuredCreate)
	a.Handle("GET /api/admin/featured/{issue}", core.Admin, featuredDetail)
	a.Handle("PATCH /api/admin/featured/{issue}", core.Admin, featuredSave)
	a.Handle("DELETE /api/admin/featured/{issue}", core.Admin, featuredDelete)
	a.Handle("POST /api/admin/featured/{issue}/publish", core.Admin, featuredPublish)
	a.Handle("GET /api/feedback", core.User, feedbackRead(false))
	a.Handle("GET /api/feedback/{ticketId}", core.User, feedbackRead(false))
	a.Handle("POST /api/feedback", core.User, feedbackCreate)
	a.Handle("GET /api/admin/feedback", core.Admin, feedbackRead(true))
	a.Handle("GET /api/admin/feedback/{ticketId}", core.Admin, feedbackRead(true))
	a.Handle("POST /api/admin/feedback/{ticketId}/handle", core.Admin, feedbackHandle)
	a.Handle("POST /api/reports", core.User, reportCreate)
	a.Handle("GET /api/admin/reports", core.Admin, reportsList)
	a.Handle("POST /api/admin/reports/{reportId}/handle", core.Admin, reportHandle)
	a.Handle("GET /api/admin/users", core.Admin, usersList)
	a.Handle("PATCH /api/admin/users/{userId}", core.Admin, userChange)
	a.Handle("GET /api/admin/settings", core.Admin, settingsRead)
	a.Handle("PUT /api/admin/settings", core.Admin, settingsUpdate)
	a.Handle("GET /api/admin/operations", core.Admin, operations)
}

func field(message, path, detail string) error {
	return &core.Error{Status: 400, Code: "input_invalid", Message: message, Fields: []M{{"path": path, "message": detail}}}
}
func missing(message string) error { return core.Fail(404, "target_unavailable", message) }
func conflict(message string, ctx M) error {
	return &core.Error{Status: 409, Code: "version_conflict", Message: message, Context: ctx}
}
func text(v any) string { s, _ := v.(string); return s }
func trim(v any) string { return strings.TrimSpace(text(v)) }
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func integer(v any) (int64, bool) {
	n, ok := v.(float64)
	return int64(n), ok && float64(int64(n)) == n
}

// JavaScript string limits count UTF-16 units, not UTF-8 bytes.
func length(s string) int {
	n := 0
	for _, c := range s {
		n += utf16.RuneLen(c)
	}
	return n
}
func prefix(s string, n int) string {
	for i, c := range s {
		n -= utf16.RuneLen(c)
		if n < 0 {
			return s[:i]
		}
	}
	return s
}
func pageNumber(r *request) int {
	p, e := strconv.ParseInt(r.Query("page"), 10, 32)
	if e != nil || p < 1 {
		return 1
	}
	return int(p)
}
func page(items []M, total, p, size int) M {
	pages := (total + size - 1) / size
	return M{"items": items, "page": p, "page_size": size, "total": total, "total_pages": pages, "has_previous": p > 1, "has_next": p < pages}
}

type querier interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// SELECTs explicitly alias the public fields. SQLite NULL values stay JSON null.
func query(db querier, stmt string, args ...any) ([]M, error) {
	rows, e := db.Query(stmt, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	cols, e := rows.Columns()
	if e != nil {
		return nil, e
	}
	values := make([]any, len(cols))
	ptr := make([]any, len(cols))
	for i := range values {
		ptr[i] = &values[i]
	}
	result := []M{}
	for rows.Next() {
		if e = rows.Scan(ptr...); e != nil {
			return nil, e
		}
		row := M{}
		for i, k := range cols {
			row[k] = values[i]
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
func transaction(r *request, fn func(*sql.Tx) (any, error)) (any, error) {
	var out any
	err := core.Transaction(r, func(tx *sql.Tx) error { var e error; out, e = fn(tx); return e })
	return out, err
}

func record(tx *sql.Tx, now int64, action, key, actorKind, actorID, targetKind, targetID string, snapshot, changes M, reason string) error {
	before, e := json.Marshal(snapshot)
	if e != nil {
		return e
	}
	after, e := json.Marshal(changes)
	if e != nil {
		return e
	}
	res, e := tx.Exec(`INSERT INTO operation_records(id,action_type,operation_key,actor_kind,actor_user_id,target_type,target_id,target_snapshot,changes,reason,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(action_type,operation_key) DO NOTHING`, core.ID(), action, key, actorKind, actorID, targetKind, targetID, string(before), string(after), reason, now)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil || n == 1 {
		return e
	}
	var oldBefore, oldAfter string
	e = tx.QueryRow(`SELECT target_snapshot,changes FROM operation_records WHERE action_type=? AND operation_key=? AND actor_kind=? AND actor_user_id=? AND target_type=? AND target_id=? AND reason=?`, action, key, actorKind, actorID, targetKind, targetID, reason).Scan(&oldBefore, &oldAfter)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if e == nil && equalJSON(oldBefore, before) && equalJSON(oldAfter, after) {
		return nil
	}
	return core.Fail(409, "request_key_reused", "同一 operation_key 已用于内容不同的操作。")
}
func equalJSON(old string, current []byte) bool {
	var a, b any
	return json.Unmarshal([]byte(old), &a) == nil && json.Unmarshal(current, &b) == nil && reflect.DeepEqual(a, b)
}

func notify(tx *sql.Tx, now int64, kind, recipient, actor, key, detail, link string, entity any) (int64, error) {
	if recipient == actor || recipient == "" {
		return 0, nil
	}
	res, e := tx.Exec(`INSERT INTO notifications(id,recipient_id,kind,actor_id,content_entity_id,deduplication_key,detail,link_url,created_at) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(deduplication_key) DO NOTHING`, core.ID(), recipient, kind, actor, entity, key, strings.TrimSpace(detail), nullable(link), now)
	if e != nil {
		return 0, e
	}
	return res.RowsAffected()
}

// Only a new ticket/report consumes a point. Limit and Refund use their own
// connection, so neither may run while the business transaction holds a lock.
func limitedCreate(r *request, action string, create func(*sql.Tx, int64) (string, bool, error)) (any, error) {
	spec, limit, description, idKey := "rate_limits.feedback_per_hour", 10, "每用户每小时最多 10 次问题反馈提交", "ticketId"
	if action == "report" {
		spec, limit, description, idKey = "rate_limits.reports_per_hour", 20, "每用户每小时最多 20 次举报提交", "reportId"
	}
	if e := core.Limit(r, spec, limit, time.Hour); e != nil {
		var domain *core.Error
		if errors.As(e, &domain) && domain.Code == "rate_limited" {
			var configured int
			if err := r.DB.QueryRow(`SELECT CAST(value AS INTEGER) FROM site_settings WHERE key=? AND json_type(value)='integer'`, spec).Scan(&configured); err == nil && configured > 0 {
				limit = configured
			}
			domain.Context["action"] = action
			domain.Context["limit"] = limit
			domain.Context["window_seconds"] = 3600
			domain.Message = fmt.Sprintf("操作太频繁：%s，请在 %v 秒后重试。", description, domain.Context["retry_after_seconds"])
		}
		return nil, e
	}
	var id string
	var created bool
	e := core.Transaction(r, func(tx *sql.Tx) error { var err error; id, created, err = create(tx, core.Now()); return err })
	if e != nil || !created {
		if refundErr := core.Refund(r, spec); e == nil && refundErr != nil {
			return nil, refundErr
		}
	}
	if e != nil {
		return nil, e
	}
	data := M{idKey: id, "created": created}
	if created {
		return r.JSON(201, data)
	}
	return data, nil
}
