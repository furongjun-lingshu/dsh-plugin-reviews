// Package content implements review drafts, public reading, comments and moderation.
package content

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"review/internal/core"
)

type M = core.M
type request = core.Request

func Register(a *core.App) {
	a.Handle("POST /api/drafts", core.User, createDraft)
	a.Handle("GET /api/drafts", core.User, getDraft)
	a.Handle("PUT /api/drafts", core.User, saveDraft)
	a.Handle("PATCH /api/drafts", core.User, submitDraft)
	a.Handle("DELETE /api/drafts", core.User, deleteDrafts)
	a.Handle("POST /api/drafts/batch-delete", core.User, deleteDrafts)
	a.Handle("POST /api/drafts/plugin", core.User, bindPlugin)
	a.Handle("GET /api/reviews", core.Public, listReviews)
	a.Handle("GET /api/reviews/{reviewId}", core.Public, getReview)
	a.Handle("GET /api/reviews/{reviewId}/revisions", core.Public, revisions)
	a.Handle("POST /api/reviews/{reviewId}/edit-draft", core.User, editDraft)
	a.Handle("GET /api/reviews/{reviewId}/helpful", core.Public, helpful)
	a.Handle("POST /api/reviews/{reviewId}/helpful", core.User, helpful)
	a.Handle("POST /api/reviews/{reviewId}/withdraw", core.User, control)
	a.Handle("GET /api/content/{contentId}/comments", core.Public, listComments)
	a.Handle("GET /api/content/{contentId}/comments/{commentId}/replies", core.Public, listComments)
	a.Handle("POST /api/content/{contentId}/comments", core.User, writeComment)
	a.Handle("PUT /api/content/{contentId}/comments/{commentId}", core.User, writeComment)
	a.Handle("DELETE /api/content/{contentId}/comments/{commentId}", core.User, deleteComment)
	a.Handle("GET /api/admin/submissions", core.Admin, submissions)
	a.Handle("POST /api/admin/submissions/{submissionId}/decisions", core.Admin, decide)
	a.Handle("POST /api/admin/content/{contentId}/visibility", core.Admin, control)
}

func transact(r *request, status int, f func(*sql.Tx) (M, error)) (any, error) {
	var result M
	err := core.Transaction(r, func(tx *sql.Tx) error { var e error; result, e = f(tx); return e })
	if err != nil {
		return nil, err
	}
	return r.JSON(status, result)
}
func bind(r *request) (M, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	if b == nil {
		return nil, core.Invalid("请求体必须是 JSON 对象。")
	}
	return b, nil
}
func text(v any) string      { s, _ := v.(string); return s }
func whitespace(c rune) bool { return c == '\ufeff' || unicode.IsSpace(c) }
func trim(s string) string   { return strings.TrimFunc(s, whitespace) }
func blank(v any) bool       { return trim(text(v)) == "" }
func units(s string) int {
	n := 0
	for _, c := range s {
		n += utf16.RuneLen(c)
	}
	return n
}
func integer(v any) (int64, bool) {
	n, ok := v.(float64)
	return int64(n), ok && n == float64(int64(n)) && n >= 0
}
func optional(v any) any {
	if s, ok := v.(string); ok {
		return s
	}
	return nil
}
func field(path, msg string) error {
	return &core.Error{Status: 400, Code: "input_invalid", Message: msg, Fields: []M{{"path": path, "message": msg}}}
}
func stale(msg string, ctx M) error {
	return &core.Error{Status: 409, Code: "version_conflict", Message: msg, Context: ctx}
}
func reused() error {
	return core.Fail(409, "request_key_reused", "同一请求标识不能对应不同的请求内容。")
}
func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return core.Missing()
	}
	return err
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func checkID(id, path string) error {
	if !uuid.MatchString(id) {
		return field(path, "必须是规范 UUIDv7")
	}
	return nil
}

// Digest inputs use a closed set of ASCII keys whose en collation matches Go's
// sorted map keys. Like JSON.stringify, do not escape HTML or line separators.
var separators = regexp.MustCompile(`\\+u202[89]`)

func encode(v any) string {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		panic(err)
	} // only JSON values produced by Bind or constructed here
	s := strings.TrimSuffix(buf.String(), "\n")
	if !strings.Contains(s, `\u202`) {
		return s
	}
	return separators.ReplaceAllStringFunc(s, func(x string) string {
		if len(x)%2 != 0 {
			return x
		}
		sep := "\u2028"
		if strings.HasSuffix(x, "9") {
			sep = "\u2029"
		}
		return x[:len(x)-6] + sep
	})
}
func digest(v M) string { return core.Digest(encode(v)) }
func iso(ms *int64) any {
	if ms == nil {
		return nil
	}
	return time.UnixMilli(*ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

type paging struct{ page, size int }

func pageOf(r *request) (paging, error) {
	p := paging{1, 20}
	q := r.R.URL.Query()
	for k, dest := range map[string]*int{"page": &p.page, "page_size": &p.size} {
		if q.Has(k) {
			v, err := strconv.ParseFloat(trim(q.Get(k)), 64)
			if err != nil || v < 1 || v > 9007199254740991 || float64(int(v)) != v {
				return p, field(k, "分页参数必须是正整数。")
			}
			*dest = int(v)
		}
	}
	if p.size != 10 && p.size != 20 && p.size != 50 {
		return p, field("page_size", "每页条数只允许 10、20、50。")
	}
	return p, nil
}
func (p paging) offset() int { return (p.page - 1) * p.size }
func (p paging) build(items []M, total int) M {
	pages := (total + p.size - 1) / p.size
	return M{"items": items, "total": total, "page": p.page, "page_size": p.size, "total_pages": pages, "has_previous": p.page > 1, "has_next": p.page < pages}
}
func audit(tx *sql.Tx, action, key, kind string, actor any, target, id string, snapshot, changes M, reason string, task any, now int64) error {
	res, e := tx.Exec(`INSERT INTO operation_records(id,action_type,operation_key,actor_kind,actor_user_id,target_type,target_id,target_snapshot,changes,reason,task_id,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(action_type,operation_key) DO NOTHING`, core.ID(), action, key, kind, actor, target, id, encode(snapshot), encode(changes), reason, task, now)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e == nil && n == 0 {
		return reused()
	}
	return e
}
