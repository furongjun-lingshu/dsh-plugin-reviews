package packs

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf16"

	"review/internal/core"
)

type M = core.M
type request = core.Request
type queryer interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

func Register(a *core.App) {
	v := newVerifier()
	register(a, v)
	if a.DB != nil {
		v.resume(a.DB)
	}
}

func register(a *core.App, v *verifier) {
	a.Handle("GET /api/packs", core.Public, publicList)
	a.Handle("GET /api/packs/{packId}", core.Public, detail)
	a.Handle("GET /api/me/packs", core.User, mine)
	a.Handle("GET /api/admin/packs", core.Admin, queue)
	a.Handle("GET /api/admin/pack-appeals", core.Admin, pendingAppeals)
	a.Handle("GET /api/pack-releases/{releaseId}", core.User, editView)
	a.Handle("GET /api/pack-releases/{releaseId}/appeals", core.User, appeals)
	a.Handle("GET /api/pack-releases/{releaseId}/helpful", core.Public, helpful)
	a.Handle("GET /api/pack-releases/{releaseId}/reviews", core.Public, releaseReviews)
	a.Handle("GET /api/pack-reviews/{reviewId}", core.Public, reviewDetail)
	a.Handle("POST /api/packs", core.User, v.write(createDraft, 201, true))
	a.Handle("POST /api/packs/{packId}/releases", core.User, v.write(createDraft, 201, true))
	a.Handle("PATCH /api/pack-releases/{releaseId}", core.User, v.write(editDraft, 200, true))
	a.Handle("DELETE /api/pack-releases/{releaseId}", core.User, v.write(deleteDraft, 200, false))
	a.Handle("POST /api/pack-releases/{releaseId}/submit", core.User, v.write(submit, 200, false))
	a.Handle("POST /api/pack-releases/{releaseId}/review", core.Admin, v.write(moderate, 200, true))
	a.Handle("POST /api/pack-releases/{releaseId}/appeals", core.User, v.write(appeal, 200, true))
	a.Handle("POST /api/admin/pack-appeals/{appealId}", core.Admin, v.write(resolve, 200, true))
	a.Handle("POST /api/packs/{packId}/releases/{releaseId}/withdraw", core.User, v.write(withdraw, 200, true))
	a.Handle("POST /api/packs/{packId}/favorite", core.User, v.write(toggleFavorite, 200, false))
	a.Handle("POST /api/pack-releases/{releaseId}/helpful", core.User, v.write(toggleHelpful, 200, false))
	a.Handle("POST /api/pack-releases/{releaseId}/reviews", core.User, v.write(createReview, 201, true))
}

const submissionLimit = "rate_limits.plugin_submissions_per_hour"

type mutation func(*request, *sql.Tx, M) (M, error)

// Optional operation keys are user- and endpoint-scoped. Never store the input
// (which may include private configuration), only its digest and the receipt.
func replay(db queryer, key, digest string) (M, error) {
	var saved, body string
	err := db.QueryRow(`SELECT json_extract(target_snapshot,'$.digest'), changes FROM operation_records WHERE action_type='pack.request' AND operation_key=?`, key).Scan(&saved, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if saved != digest {
		return nil, core.Conflict("同一幂等键不能用于不同的请求。")
	}
	var out M
	err = json.Unmarshal([]byte(body), &out)
	return out, err
}

func (v *verifier) write(fn mutation, status int, bodyRequired bool) func(*request) (any, error) {
	return func(r *request) (any, error) {
		var body M
		if bodyRequired {
			if err := r.Bind(&body); err != nil {
				return nil, err
			}
			if body == nil {
				return nil, core.Invalid("请求体必须是对象。")
			}
		}
		var key, digest string
		if raw := strings.TrimSpace(r.R.Header.Get("Idempotency-Key")); raw != "" {
			if len(raw) > 256 {
				return nil, core.Invalid("幂等键过长。")
			}
			key = core.Digest(r.UserID + "\x00" + r.R.Method + "\x00" + r.R.URL.EscapedPath() + "\x00" + raw)
			digest = core.Digest(encode(body))
			if saved, err := replay(r.DB, key, digest); err != nil || saved != nil {
				return core.Result{Status: status, Data: saved}, err
			}
		}
		limited := status == http.StatusCreated && r.Param("releaseId") == ""
		if limited {
			if err := core.Limit(r, submissionLimit, 10, time.Hour); err != nil {
				return nil, err
			}
		}
		var result M
		var replayed bool
		err := core.Transaction(r, func(tx *sql.Tx) error {
			var err error
			if key != "" {
				result, err = replay(tx, key, digest)
				if err != nil {
					return err
				}
				if result != nil {
					replayed = true
					return nil
				}
			}
			result, err = fn(r, tx, body)
			if err != nil {
				return err
			}
			if key != "" {
				_, err = tx.Exec(`INSERT INTO operation_records(id,action_type,operation_key,actor_kind,actor_user_id,target_type,target_id,target_snapshot,changes,reason,request_reference,created_at) VALUES(?,'pack.request',?,'user',?,'pack_request',?,?,?,'整合包幂等回执',?,?)`, core.ID(), key, r.UserID, key, encode(M{"digest": digest}), encode(result), r.RequestID, core.Now())
			}
			return err
		})
		if limited && (err != nil || replayed) {
			_ = core.Refund(r, submissionLimit)
		}
		if err != nil {
			return nil, err
		}
		if !replayed && result["outcome"] == "verifying" {
			v.start(r.DB, r.Param("releaseId"))
		}
		return r.JSON(status, result)
	}
}

func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return core.Missing()
	}
	return err
}
func text(v any) string { s, _ := v.(string); return strings.TrimSpace(s) }
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}
func fallback(s, d string) string {
	if s == "" {
		return d
	}
	return s
}
func length(s string) int {
	n := 0
	for _, c := range s {
		n += utf16.RuneLen(c)
	}
	return n
}
func encode(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
func invalid(path, why string) error {
	return &core.Error{Status: 400, Code: "input_invalid", Message: why, Fields: []M{{"path": path, "message": why}}}
}
func required(b M, key string, limit int) error {
	s := text(b[key])
	if s == "" || length(s) > limit || strings.ContainsRune(s, 0) {
		return invalid(key, fmt.Sprintf("%s 需为 1–%d 个字符。", key, limit))
	}
	b[key] = s
	return nil
}

// Columns use API field aliases; values stay typed, including SQL NULL.
func rows(db queryer, query string, args ...any) ([]M, error) {
	rs, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()
	cols, err := rs.Columns()
	if err != nil {
		return nil, err
	}
	vals := make([]any, len(cols))
	ptr := make([]any, len(cols))
	for i := range vals {
		ptr[i] = &vals[i]
	}
	out := []M{}
	for rs.Next() {
		if err = rs.Scan(ptr...); err != nil {
			return nil, err
		}
		row := M{}
		for i, k := range cols {
			row[k] = vals[i]
		}
		out = append(out, row)
	}
	return out, rs.Err()
}
func one(db queryer, query string, args ...any) (M, error) {
	list, err := rows(db, query, args...)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, core.Missing()
	}
	return list[0], nil
}
func list(items []M, err error) (any, error) { return M{"items": items, "total": len(items)}, err }
