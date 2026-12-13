// Package forum implements discussion boards, posts, replies and private drafts.
package forum

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"

	"review/internal/core"
)

type M = core.M

type connection interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

func Register(a *core.App) {
	a.Handle("GET /api/forum/boards", core.Public, listBoards)
	a.Handle("GET /api/forum/boards/{slug}", core.Public, getBoard)
	a.Handle("GET /api/forum/boards/{slug}/posts", core.Public, listPosts)
	a.Handle("GET /api/forum/posts", core.Public, listPosts)
	a.Handle("GET /api/forum/posts/{postId}", core.Public, getPost)
	a.Handle("GET /api/forum/posts/{postId}/replies", core.Public, listReplies)
	a.Handle("GET /api/me/forum-posts", core.User, listMine)
	a.Handle("POST /api/forum/posts", core.User, createPost)
	a.Handle("PATCH /api/forum/posts/{postId}", core.User, editPost)
	a.Handle("DELETE /api/forum/posts/{postId}", core.User, deletePost)
	a.Handle("POST /api/forum/posts/{postId}/pin", core.User, pinPost)
	a.Handle("POST /api/forum/posts/{postId}/like", core.User, toggleLike)
	a.Handle("POST /api/forum/posts/{postId}/replies", core.User, createReply)
	a.Handle("DELETE /api/forum/replies/{replyId}", core.User, deleteReply)
	a.Handle("POST /api/forum/replies/{replyId}/like", core.User, toggleLike)
	a.Handle("POST /api/forum/attachments", core.User, registerAttachment)
	a.Handle("GET /api/forum/drafts", core.User, listDrafts)
	a.Handle("POST /api/forum/drafts", core.User, saveDraft)
	a.Handle("GET /api/forum/drafts/{draftId}", core.User, getDraft)
	a.Handle("PATCH /api/forum/drafts/{draftId}", core.User, saveDraft)
	a.Handle("DELETE /api/forum/drafts/{draftId}", core.User, deleteDraft)
	a.Handle("POST /api/forum/drafts/{draftId}", core.User, publishDraft)
	a.Handle("GET /api/forum/applications", core.User, myApplications)
	a.Handle("POST /api/forum/applications", core.User, submitApplication)
	a.Handle("GET /api/admin/forum/applications", core.Admin, applicationQueue)
	a.Handle("POST /api/admin/forum/applications/{applicationId}", core.Admin, reviewApplication)
	// Owners and moderators are ordinary users outside their own board.
	a.Handle("GET /api/admin/forum/boards/{boardId}", core.User, boardMembers)
	a.Handle("POST /api/admin/forum/boards/{boardId}", core.User, manageBoard)
}

func transact(r *core.Request, status int, f func(*sql.Tx) (M, error)) (any, error) {
	var data M
	err := core.Transaction(r, func(tx *sql.Tx) error {
		var e error
		data, e = f(tx)
		return e
	})
	if err != nil {
		return nil, err
	}
	if status == 200 {
		return data, nil
	}
	return r.JSON(status, data)
}

func missing(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return core.Missing()
	}
	return err
}

func str(v any) string { s, _ := v.(string); return strings.TrimSpace(s) }
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// The TypeScript validation limits are measured in UTF-16 code units.
func length(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}
func checkText(s, field string, maxLen int, required bool) error {
	if required && s == "" {
		return core.Invalid(field + "不能为空。")
	}
	if length(s) > maxLen {
		return core.Invalid(fmt.Sprintf("%s不能超过 %d 字。", field, maxLen))
	}
	return nil
}

func pageNumber(r *core.Request) int {
	n, err := strconv.ParseInt(r.Query("page"), 10, 32)
	if err != nil {
		return 1
	}
	return max(1, int(n))
}
func pageResult(items []M, total, page, size int) M {
	pages := (total + size - 1) / size
	return M{"items": items, "total": total, "page": page, "page_size": size, "total_pages": pages, "has_previous": page > 1, "has_next": page < pages}
}

// queryMaps is only for explicit projections aliased to API field names. SQLite
// NULLs stay nil; integer flags are converted by the caller.
func queryMaps(db connection, query string, args ...any) ([]M, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	items := []M{}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		m := make(M, len(cols))
		for i, k := range cols {
			m[k] = vals[i]
		}
		items = append(items, m)
	}
	return items, rows.Err()
}

func setting[T any](db connection, key string, fallback T) (T, error) {
	var raw string
	err := db.QueryRow(`SELECT value FROM site_settings WHERE key=?`, key).Scan(&raw)
	if err == sql.ErrNoRows {
		return fallback, nil
	}
	if err != nil {
		return fallback, err
	}
	var value *T
	if json.Unmarshal([]byte(raw), &value) != nil || value == nil {
		return fallback, nil
	}
	return *value, nil
}

// Reuse the original fixed windows and keys. A failed write rolls back its
// point with the rest of the transaction, including failed draft publication.
func consume(tx *sql.Tx, r *core.Request, action string) error {
	key, limit, window := "forum_post_per_hour", 10, int64(3600000)
	switch action {
	case "forum_reply":
		key, limit = "forum_reply_per_hour", 30
	case "forum_board_application":
		key, limit, window = "forum_board_applications_per_day", 3, 86400000
	}
	configured, err := setting(tx, "rate_limits."+key, limit)
	if err != nil {
		return err
	}
	if configured > 0 {
		limit = configured
	}
	now := core.Now()
	var points int
	var expire int64
	err = tx.QueryRow(`INSERT INTO rate_limiter_flexible(key,points,expire) VALUES (?,1,?)
 ON CONFLICT(key) DO UPDATE SET points=CASE WHEN expire<=? THEN 1 ELSE points+1 END,
 expire=CASE WHEN expire<=? THEN excluded.expire ELSE expire END RETURNING points,COALESCE(expire,?)`, "rlflx:"+action+":"+r.UserID, now+window, now, now, now+window).Scan(&points, &expire)
	if err != nil {
		return err
	}
	if points > limit {
		wait := max(1, (expire-now+999)/1000)
		r.W.Header().Set("Retry-After", strconv.FormatInt(wait, 10))
		return &core.Error{
			Status: 429, Code: "rate_limited",
			Message: fmt.Sprintf("操作太频繁，请在 %d 秒后重试。", wait),
			Context: M{"action": action, "limit": limit, "window_seconds": window / 1000, "retry_after_seconds": wait},
		}
	}
	return nil
}

func notify(tx *sql.Tx, actor, recipient, kind, key, detail string, now int64) error {
	if actor == recipient {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO notifications(id,recipient_id,kind,actor_id,deduplication_key,detail,created_at)
 VALUES(?,?,?,?,?,?,?) ON CONFLICT(deduplication_key) DO NOTHING`, core.ID(), recipient, kind, actor, key+":"+recipient, detail, now)
	return err
}
