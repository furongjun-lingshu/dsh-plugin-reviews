package catalog

import (
	"database/sql"
	"encoding/json"
	"os"
	"review/internal/core"
	"slices"
	"strconv"
	"strings"
	"time"
)

const defaultQuery = "topic:dsh-plugin"

type config struct {
	daily, auth                                        bool
	maxPlugins, maxRequests, maxCandidates, configured int
	unknown                                            []string
}

var knownSettings = strings.Fields(`rate_limits.comment_changes_per_minute rate_limits.plugin_submissions_per_hour rate_limits.reports_per_hour rate_limits.corrections_per_hour rate_limits.feedback_per_hour rate_limits.forum_post_per_hour feedback.max_attachments feedback.enabled rate_limits.forum_reply_per_hour rate_limits.forum_board_applications_per_day forum.banned_words forum.enabled discovery.max_plugins_per_run media.max_image_bytes media.max_images_per_review imports.max_markdown_bytes home.latest_review_count home.recent_plugin_count catalog.install_check_validity_seconds discovery.daily_enabled roles.application_cooldown_days roles.enabled rate_limits.role_applications_per_day`)

func settings(db *sql.DB) (config, error) {
	c := config{daily: true, auth: text(os.Getenv("GITHUB_TOKEN")) != "", configured: 30, maxPlugins: 12, maxRequests: 58, maxCandidates: 10, unknown: []string{}}
	if c.auth {
		c.maxPlugins, c.maxRequests, c.maxCandidates = 30, 400, 12
	}
	rows, e := db.Query(`SELECT key,value FROM site_settings ORDER BY key`)
	if e != nil {
		return c, e
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if e = rows.Scan(&k, &v); e != nil {
			return c, e
		}
		switch k {
		case "discovery.max_plugins_per_run":
			if n, e := strconv.Atoi(v); e == nil && n > 0 {
				c.configured = n
			}
		case "discovery.daily_enabled":
			c.daily = v == "true"
		default:
			if !slices.Contains(knownSettings, k) {
				c.unknown = append(c.unknown, k)
			}
		}
	}
	return c, rows.Err()
}
func runs(r *core.Request) (any, error) {
	rows, e := query(r.DB, `SELECT id AS taskId,deduplication_key AS deduplicationKey,processing_state AS state,attempt_count AS attempts,last_error_code AS lastErrorCode,last_error_summary AS lastErrorSummary,progress AS summary,created_at AS createdAt,finished_at AS finishedAt FROM background_tasks WHERE task_type='plugin_discovery' ORDER BY created_at DESC,id DESC LIMIT 10`)
	if e != nil {
		return nil, e
	}
	for _, row := range rows {
		var data any
		if json.Unmarshal([]byte(text(row["summary"])), &data) != nil {
			data = nil
		}
		row["summary"] = data
	}
	c, e := settings(r.DB)
	if e != nil {
		return nil, e
	}
	return M{"runs": rows, "config": M{"dailyEnabled": c.daily, "maxPluginsPerRun": c.configured, "effectiveMaxPlugins": min(c.maxPlugins, c.configured), "authenticated": c.auth, "maxRequests": c.maxRequests, "query": defaultQuery}, "settingsUnknownKeys": c.unknown}, nil
}
func enqueue(r *core.Request) (any, error) {
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	key := text(b["requestKey"])
	if key == "" {
		return nil, invalid("requestKey", "缺少请求标识。")
	}
	c, e := settings(r.DB)
	if e != nil {
		return nil, e
	}
	cap := min(c.maxPlugins, c.configured)
	if n, ok := b["maxPlugins"].(float64); ok {
		if n < 1 || n > 200 || n != float64(int(n)) {
			return nil, invalid("maxPlugins", "maxPlugins 必须是 1..200 的整数。")
		}
		cap = min(c.maxPlugins, int(n))
	}
	id, created, e := c.queue(r.DB, "manual:"+key, r.UserID, cap, core.Now())
	if e != nil {
		return nil, e
	}
	return r.JSON(202, M{"taskId": id, "created": created, "maxPlugins": cap})
}
func (c config) queue(db *sql.DB, key, user string, cap int, now int64) (string, bool, error) {
	payload := M{"run_key": key, "query": defaultQuery, "search_pages": 2, "per_page": 30, "max_candidates": c.maxCandidates, "max_plugins": cap, "max_requests": c.maxRequests}
	id := core.ID()
	res, e := db.Exec(`INSERT INTO background_tasks(id,task_type,deduplication_key,requested_by,payload,scheduling_group,processing_state,available_at,created_at,updated_at)
 VALUES(?,'plugin_discovery',?,?,?,'plugin_discovery_schedule','queued',?,?,?) ON CONFLICT(task_type,deduplication_key) DO NOTHING`, id, key, nullable(user), encode(payload), now, now, now)
	if e != nil {
		return "", false, e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return "", false, e
	}
	if n > 0 {
		return id, true, nil
	}
	e = db.QueryRow(`SELECT id FROM background_tasks WHERE task_type='plugin_discovery' AND deduplication_key=?`, key).Scan(&id)
	return id, false, e
}
func dailyKey(now time.Time) string {
	return "daily:" + now.In(time.FixedZone("Asia/Shanghai", 8*3600)).Format("2006-01-02")
}

// EnsureDaily may be called repeatedly from the worker loop; disabled days
// return an empty task ID and an existing run is never enqueued twice.
func EnsureDaily(db *sql.DB, now time.Time) (string, bool, error) {
	if os.Getenv("DSH_REVIEW_CATALOG_OFFLINE") == "1" || os.Getenv("DSH_REVIEW_DISCOVERY_DAILY") == "0" {
		return "", false, nil
	}
	c, e := settings(db)
	if e != nil || !c.daily {
		return "", false, e
	}
	return c.queue(db, dailyKey(now), "", min(c.maxPlugins, c.configured), now.UnixMilli())
}
