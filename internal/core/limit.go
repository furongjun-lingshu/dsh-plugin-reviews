package core

import (
	"database/sql"
	"errors"
	"net"
	"strconv"
	"time"
)

var actionNames = map[string]string{
	"rate_limits.plugin_submissions_per_hour": "plugin_submission", "rate_limits.corrections_per_hour": "correction",
	"rate_limits.comment_changes_per_minute": "comment_change", "rate_limits.feedback_per_hour": "feedback", "rate_limits.reports_per_hour": "report",
}

func limitKey(r *Request, bucket string) string {
	subject := r.UserID
	if subject == "" {
		subject, _, _ = net.SplitHostPort(r.R.RemoteAddr)
	}
	if name := actionNames[bucket]; name != "" {
		bucket = name
	}
	return "rlflx:" + bucket + ":" + subject
}
func Limit(r *Request, bucket string, count int, window time.Duration) error {
	key := limitKey(r, bucket)
	var configured int
	err := r.DB.QueryRowContext(r.R.Context(), `SELECT CAST(value AS INTEGER) FROM site_settings WHERE key=? AND json_type(value)='integer'`, bucket).Scan(&configured)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if configured > 0 {
		count = configured
	}
	now := Now()
	var until int64
	err = r.DB.QueryRowContext(r.R.Context(), `INSERT INTO rate_limiter_flexible(key,points,expire) VALUES(?,1,?) ON CONFLICT(key) DO UPDATE SET points=CASE WHEN expire<=? THEN 1 ELSE points+1 END, expire=CASE WHEN expire<=? THEN excluded.expire ELSE expire END WHERE expire<=? OR points<? RETURNING expire`, key, now+window.Milliseconds(), now, now, now, count).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) {
		if e := r.DB.QueryRow(`SELECT expire FROM rate_limiter_flexible WHERE key=?`, key).Scan(&until); e != nil {
			return e
		}
		retry := max(int64(1), (until-now+999)/1000)
		if r.W != nil {
			r.W.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
		}
		return &Error{Status: 429, Code: "rate_limited", Message: "操作太频繁，请稍后重试。", Context: M{"retry_after_seconds": retry}}
	}
	if err == nil {
		if r.charges == nil {
			r.charges = map[string]int64{}
		}
		r.charges[key] = until
	}
	return err
}
func Refund(r *Request, bucket string) error {
	key := limitKey(r, bucket)
	until, ok := r.charges[key]
	if !ok {
		return nil
	}
	_, err := r.DB.Exec(`UPDATE rate_limiter_flexible SET points=max(0,points-1) WHERE key=? AND expire=?`, key, until)
	if err == nil {
		delete(r.charges, key)
	}
	return err
}
