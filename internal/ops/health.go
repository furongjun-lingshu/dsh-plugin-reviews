package ops

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"review/internal/core"
)

// Check catalog entries, not row counts or a full database scan on each probe.
var requiredTables = strings.Fields(`
users external_identities user_sessions repositories plugins content_entities reviews review_revisions
content_drafts draft_save_receipts content_submissions content_moderation_records comments comment_revisions
background_tasks background_task_attempts operation_records configuration_revisions site_settings
runtime_heartbeats rate_limiter_flexible notifications plugin_categories review_helpful_votes plugin_favorites
reports report_handling_records review_search plugin_correction_requests plugin_correction_handling_records
plugin_field_overrides plugin_packs plugin_pack_releases plugin_pack_release_items plugin_pack_release_files
plugin_pack_favorites pack_reviews pack_review_revisions pack_release_helpful_votes plugin_install_checks
plugin_pack_appeals user_preferences batch_jobs batch_job_items batch_input_files batch_input_upload_attempts
batch_item_input_links featured_columns featured_column_items featured_subscriptions feedback_tickets
feedback_handling_records feedback_attachment_links forum_boards forum_board_moderators forum_board_posting_rules
forum_posts forum_post_replies forum_post_likes forum_post_reply_likes forum_board_applications
forum_post_attachment_links forum_reply_attachment_links forum_post_drafts forum_post_draft_attachment_links
forum_post_screenings pack_favorites post_favorites user_roles role_applications plugin_ownerships`)

func heartbeat(age int64) string {
	switch {
	case age >= 120000:
		return "dead"
	case age >= 30000:
		return "stale"
	default:
		return "ok"
	}
}

func healthReport(r *core.Request) core.M {
	ctx, cancel := context.WithTimeout(r.R.Context(), 5*time.Second)
	defer cancel()
	now := core.Now()
	status := "ok"
	var checks []core.M
	check := func(name string, ok bool, detail string) {
		c := core.M{"name": name, "ok": ok}
		if detail != "" {
			c["detail"] = detail
		}
		checks = append(checks, c)
	}
	var version *string
	var fk bool
	var journal, tables string
	err := r.DB.QueryRowContext(ctx, `SELECT max(version), (SELECT * FROM pragma_foreign_keys),
		(SELECT * FROM pragma_journal_mode), (SELECT group_concat(name, ',') FROM sqlite_schema WHERE type='table')
		FROM schema_migrations`).Scan(&version, &fk, &journal, &tables)
	if err != nil {
		status = "fail"
		check("db.readable", false, "无法读取数据库结构")
	} else {
		check("db.readable", true, "")
		fkDetail := "已启用"
		if !fk {
			fkDetail = "未启用（外键约束不会生效）"
			status = "fail"
		}
		check("db.foreign_keys", fk, fkDetail)
		check("db.journal_mode", journal == "wal", journal)
		present := map[string]bool{}
		for name := range strings.SplitSeq(tables, ",") {
			present[name] = true
		}
		var missing []string
		for _, name := range requiredTables {
			if !present[name] {
				missing = append(missing, name)
			}
		}
		detail := "齐全"
		if len(missing) != 0 {
			detail = "缺少：" + strings.Join(missing, ", ")
			status = "fail"
		}
		check("db.required_tables", len(missing) == 0, detail)
	}

	disk := core.M{"free_mb": nil, "ok": false}
	path, err := databasePath(ctx, r.DB)
	var mb uint64
	if err == nil {
		mb, err = freeMB(filepath.Dir(path))
	}
	if err != nil {
		check("disk.free", false, "读不到磁盘余量")
	} else {
		disk["free_mb"], disk["ok"] = mb, mb >= 200
		check("disk.free", mb >= 200, fmt.Sprintf("%d MB", mb))
	}
	if err != nil || mb < 200 {
		status = "fail"
	}

	worker := core.M{"state": "missing", "age_ms": nil}
	var beat int64
	detail := "从没写过心跳（worker 没跑过？）"
	err = r.DB.QueryRowContext(ctx, `SELECT beat_at FROM runtime_heartbeats WHERE name='worker'`).Scan(&beat)
	if err == nil {
		age := max(int64(0), now-beat)
		worker["state"], worker["age_ms"] = heartbeat(age), age
		detail = fmt.Sprintf("上次心跳在 %d 秒前", (age+500)/1000)
	} else if err != sql.ErrNoRows {
		detail = "读不到心跳表"
	}
	check("worker.heartbeat", worker["state"] == "ok", detail)
	if r.Query("worker") == "1" && worker["state"] != "ok" {
		status = "fail"
	}
	return core.M{"status": status, "checked_at": now, "schema_version": version, "checks": checks, "worker": worker, "disk": disk}
}

func health(r *core.Request) (any, error) {
	report := healthReport(r)
	token := os.Getenv("DSH_REVIEW_HEALTH_TOKEN")
	if r.Query("detail") != "1" || len(token) < 16 || subtle.ConstantTimeCompare([]byte(token), []byte(r.R.Header.Get("X-Health-Token"))) != 1 {
		report = core.M{"status": report["status"], "checked_at": report["checked_at"], "schema_version": report["schema_version"]}
	}
	code := http.StatusOK
	if report["status"] == "fail" {
		code = http.StatusServiceUnavailable
	}
	// The public probe always returns ok:true (even on 503), without a business request_id.
	r.W.Header().Set("Cache-Control", "no-store")
	r.W.Header().Set("Content-Type", "application/json; charset=utf-8")
	r.W.WriteHeader(code)
	_ = json.NewEncoder(r.W).Encode(core.M{"ok": true, "data": report})
	return core.Written, nil
}
