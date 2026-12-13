// Package member implements personal settings, favorites, inbox and role applications.
package member

import (
	"database/sql"
	"encoding/json"
	"strings"
	"unicode/utf16"

	"review/internal/core"
)

type M = core.M

func Register(a *core.App) {
	a.Handle("PATCH /api/me/profile", core.User, profile)
	a.Handle("GET /api/me/preferences", core.User, preferences)
	a.Handle("PATCH /api/me/preferences", core.User, preferences)
	a.Handle("GET /api/me/notifications", core.User, notifications)
	a.Handle("POST /api/me/notifications/read", core.User, markRead)
	a.Handle("GET /api/me/favorites", core.Public, listFavorites)
	a.Handle("POST /api/me/favorites", core.User, addFavorite)
	a.Handle("DELETE /api/me/favorites", core.User, removeFavorite)
	a.Handle("POST /api/me/favorites/batch", core.User, batchFavorites)
	a.Handle("GET /api/me/favorites/folders", core.Public, listFolders)
	a.Handle("POST /api/me/favorites/folders", core.User, saveFolder)
	a.Handle("PATCH /api/me/favorites/folders/{folderId}", core.User, saveFolder)
	a.Handle("DELETE /api/me/favorites/folders/{folderId}", core.User, deleteFolder)
	a.Handle("GET /api/me/plugins", core.Public, myPlugins)
	a.Handle("POST /api/me/plugins/{pluginId}/claim", core.User, claim)
	a.Handle("GET /api/me/roles", core.Public, myRoles)
	a.Handle("POST /api/me/roles/applications", core.User, apply)
	a.Handle("DELETE /api/me/roles/applications/{id}", core.User, withdraw)
	a.Handle("GET /api/admin/plugin-ownerships", core.Admin, ownershipQueue)
	a.Handle("POST /api/admin/plugin-ownerships/{ownershipId}", core.Admin, reviewClaim)
	a.Handle("GET /api/admin/role-applications", core.Admin, applicationQueue)
	a.Handle("POST /api/admin/role-applications/{applicationId}", core.Admin, reviewApplication)
}

func invalid(msg, path, hint string, extra ...M) error {
	fields := append([]M{{"path": path, "message": hint}}, extra...)
	return &core.Error{Status: 400, Code: "input_invalid", Message: msg, Fields: fields}
}

func unavailable(msg string) error { return core.Fail(404, "target_unavailable", msg) }
func text(v any) string            { s, _ := v.(string); return s }
func optional(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// String.length in the original API counts UTF-16 code units.
func jsLen(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
	}
	return n
}
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// Select explicit API aliases, preserving nullable columns and returning [] for an empty list.
func list(db queryer, query string, args ...any) ([]M, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	values := make([]any, len(names))
	targets := make([]any, len(names))
	for i := range values {
		targets[i] = &values[i]
	}
	out := []M{}
	for rows.Next() {
		if err := rows.Scan(targets...); err != nil {
			return nil, err
		}
		item := make(M, len(names))
		for i, name := range names {
			item[name] = values[i]
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func exists(db queryer, query string, args ...any) (bool, error) {
	var found bool
	err := db.QueryRow("SELECT EXISTS("+query+")", args...).Scan(&found)
	return found, err
}

func profile(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	v, ok := b["nickname"]
	if !ok {
		return nil, invalid("缺少要保存的字段。", "nickname", "至少提供昵称")
	}
	name, ok := v.(string)
	if !ok {
		return nil, invalid("昵称必须是文本。", "nickname", "类型不正确")
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, invalid("昵称不能为空或纯空白。", "nickname", "必填且不能为纯空白。")
	}
	res, err := r.DB.Exec(`UPDATE users SET nickname=?,updated_at=? WHERE id=? AND account_status='active'`, name, core.Now(), r.UserID)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, core.Fail(403, "account_disabled", "账户已被禁用，无法执行该操作。")
	}
	return M{"nickname": name}, nil
}

func validAutosave(v any) bool {
	switch v {
	case float64(0), float64(3), float64(5), float64(10), float64(30):
		return true
	}
	return false
}
func preferences(r *core.Request) (any, error) {
	const key = "editor.autosave_seconds"
	const field = "editorAutosaveSeconds"
	if r.R.Method == "PATCH" {
		var b M
		if err := r.Bind(&b); err != nil {
			return nil, err
		}
		v, ok := b[field]
		if !ok {
			return nil, invalid("缺少要保存的字段。", field, "至少提供自动保存间隔")
		}
		if !validAutosave(v) {
			return nil, invalid("自动保存间隔只能取 0 / 3 / 5 / 10 / 30 秒。", "editorAutosaveSeconds", "取值不在允许范围内")
		}
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		_, err = r.DB.Exec(`INSERT INTO user_preferences(user_id,key,value,updated_at) VALUES(?,?,?,?)
   ON CONFLICT(user_id,key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, r.UserID, key, string(raw), core.Now())
		return M{field: v}, err
	}
	var raw string
	var v any
	err := r.DB.QueryRow(`SELECT value FROM user_preferences WHERE user_id=? AND key=?`, r.UserID, key).Scan(&raw)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}
	if json.Unmarshal([]byte(raw), &v) != nil || !validAutosave(v) {
		v = 5
	}
	return M{field: v}, nil
}
