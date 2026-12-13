// Package catalog owns the plugin directory, admission and discovery.
package catalog

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
	"unicode/utf16"

	"review/internal/core"
)

type M = core.M

func Register(a *core.App) {
	a.Handle("GET /api/plugins", core.Public, listHTTP)
	a.Handle("GET /api/plugins/search", core.Public, search)
	a.Handle("GET /api/plugins/{pluginId}", core.Public, func(r *core.Request) (any, error) { return Detail(r.DB, r.Param("pluginId")) })
	a.Handle("POST /api/plugins", core.User, submit)
	a.Handle("POST /api/plugins/{pluginId}/corrections", core.User, correct)
	a.Handle("GET /api/admin/categories", core.Admin, adminCategories)
	a.Handle("POST /api/admin/categories", core.Admin, saveCategory)
	a.Handle("DELETE /api/admin/categories", core.Admin, deleteCategory)
	a.Handle("GET /api/admin/corrections", core.Admin, corrections)
	a.Handle("POST /api/admin/corrections/{correctionId}/handle", core.Admin, handleCorrection)
	a.Handle("DELETE /api/admin/plugins/{pluginId}/overrides/{fieldKey}", core.Admin, revert)
	a.Handle("GET /api/admin/discovery", core.Admin, runs)
	a.Handle("POST /api/admin/discovery", core.Admin, enqueue)
}

func invalid(field, msg string) error {
	return &core.Error{Status: 400, Code: "input_invalid", Message: msg, Fields: []M{{"path": field, "message": msg}}}
}
func missing(msg string) error { return core.Fail(404, "target_unavailable", msg) }
func text(v any) string        { s, _ := v.(string); return strings.TrimSpace(s) }
func length(s string) int      { return len(utf16.Encode([]rune(s))) }
func clip(s string, n int) string {
	for i, r := range s {
		n -= utf16.RuneLen(r)
		if n < 0 {
			return s[:i]
		}
	}
	return s
}
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// All callers pass JSON-derived values, primitive DTOs or string slices. Avoid
// HTML escaping here: digests and correction receipts must match JSON.stringify.
func encode(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
func query(db *sql.DB, statement string, args ...any) ([]M, error) {
	rows, err := db.Query(statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	vals, ptr := make([]any, len(columns)), make([]any, len(columns))
	for i := range vals {
		ptr[i] = &vals[i]
	}
	out := []M{}
	for rows.Next() {
		if err = rows.Scan(ptr...); err != nil {
			return nil, err
		}
		m := M{}
		for i, col := range columns {
			m[col] = vals[i]
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func decodeList(raw any) []string {
	var vals []any
	out := []string{}
	if s, ok := raw.(string); ok && json.Unmarshal([]byte(s), &vals) == nil {
		for _, v := range vals {
			if text(v) != "" {
				out = append(out, v.(string))
			}
		}
	}
	return out
}

type audit struct {
	action, key, kind, user, target, id, reason, task string
	snapshot, changes                                 M
}

func (o audit) record(tx *sql.Tx) error {
	_, err := tx.Exec(`INSERT INTO operation_records(id,action_type,operation_key,actor_kind,actor_user_id,target_type,target_id,target_snapshot,changes,reason,task_id,created_at)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, core.ID(), o.action, o.key, o.kind, nullable(o.user), o.target, o.id, encode(o.snapshot), encode(o.changes), o.reason, nullable(o.task), core.Now())
	return err
}

// Reserve before probing or writing; replay and rejected submissions are free.
func limited(r *core.Request, bucket string, fn func() (M, bool, error)) (any, error) {
	if err := core.Limit(r, bucket, 10, time.Hour); err != nil {
		return nil, err
	}
	result, charge, err := fn()
	if err != nil || !charge {
		if e := core.Refund(r, bucket); e != nil {
			slog.Warn("catalog rate limit refund failed", "bucket", bucket)
		}
	}
	if err != nil {
		return nil, err
	}
	if !charge && bucket == correctionBucket {
		return result, nil
	}
	return r.JSON(201, result)
}
