package member

import (
	"database/sql"
	"review/internal/core"
)

func (k favoriteKind) checkTarget(tx *sql.Tx, id string) error {
	switch k.kind {
	case "plugin":
		ok, err := exists(tx, `SELECT 1 FROM plugins WHERE id=?`, id)
		if err != nil {
			return err
		}
		if !ok {
			return unavailable("要收藏的插件不存在。")
		}
	case "pack":
		ok, err := exists(tx, `SELECT 1 FROM plugin_packs WHERE id=?`, id)
		if err != nil {
			return err
		}
		if !ok {
			return unavailable("整合包不存在。")
		}
		ok, err = exists(tx, `SELECT 1 FROM plugin_pack_releases rel JOIN content_entities ce ON ce.id=rel.id
   WHERE rel.pack_id=? AND rel.release_number IS NOT NULL AND rel.review_status='published' AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL`, id)
		if err != nil {
			return err
		}
		if !ok {
			return unavailable("这个整合包当前没有公开版本，无法收藏。")
		}
	case "post":
		var status, state string
		err := tx.QueryRow(`SELECT status,review_state FROM forum_posts WHERE id=?`, id).Scan(&status, &state)
		if err == sql.ErrNoRows {
			return unavailable("要收藏的帖子不存在。")
		}
		if err != nil {
			return err
		}
		if status == "deleted" {
			return unavailable("该帖子已被删除，无法收藏。")
		}
		if state != "published" {
			return unavailable("该帖子正在审核中，暂时无法收藏。")
		}
	}
	return nil
}
func addFavorite(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	id := text(b["targetId"])
	if id == "" {
		id = text(b["pluginId"])
	}
	if id == "" {
		return nil, invalid("缺少收藏目标。", "targetId", "必填", M{"path": "pluginId", "message": "旧写法，兼容插件"}, M{"path": "kind", "message": "必须是 plugin / pack / post"})
	}
	k, err := parseKind(b["kind"])
	if err != nil {
		return nil, err
	}
	folder := text(b["folderId"])
	err = core.Transaction(r, func(tx *sql.Tx) error {
		if err := k.checkTarget(tx, id); err != nil {
			return err
		}
		if folder == "" {
			def, err := k.defaultFolder(tx, r.UserID)
			if err != nil {
				return err
			}
			folder = def
		} else {
			owned, err := exists(tx, `SELECT 1 FROM favorite_folders WHERE id=? AND user_id=? AND target_kind=?`, folder, r.UserID, k.kind)
			if err != nil {
				return err
			}
			if !owned {
				return invalid("收藏夹不存在。", "folderId", "需要属于你的"+map[string]string{"plugin": "插件", "pack": "整合包", "post": "帖子"}[k.kind]+"收藏夹")
			}
		}
		_, err := tx.Exec(`INSERT INTO `+k.table+`(user_id,`+k.column+`,folder_id,created_at) VALUES(?,?,?,?)
   ON CONFLICT(user_id,`+k.column+`) DO UPDATE SET folder_id=excluded.folder_id,created_at=excluded.created_at`, r.UserID, id, folder, core.Now())
		return err
	})
	return M{"favorited": true, "folderId": folder}, err
}
func removeFavorite(r *core.Request) (any, error) {
	k, err := parseKind(r.Query("kind"))
	if err != nil {
		return nil, err
	}
	id := r.Query("targetId")
	if !r.R.URL.Query().Has("targetId") {
		id = r.Query("pluginId")
	}
	if id == "" {
		return nil, invalid("缺少收藏目标。", "targetId", "必填", M{"path": "pluginId", "message": "旧写法，兼容插件"})
	}
	// A withdrawn or deleted target must still be removable.
	_, err = r.DB.Exec(`DELETE FROM `+k.table+` WHERE user_id=? AND `+k.column+`=?`, r.UserID, id)
	return M{"favorited": false}, err
}
func batchFavorites(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	action := text(b["action"])
	if action != "remove" && action != "move" {
		return nil, invalid("批量操作类型不合法。", "action", "remove | move")
	}
	ids, ok := b["pluginIds"].([]any)
	if !ok {
		return nil, invalid("pluginIds 必须是字符串数组。", "pluginIds", "类型不正确")
	}
	if len(ids) == 0 {
		return nil, invalid("请选择要操作的插件。", "pluginIds", "至少一个")
	}
	if len(ids) > 200 {
		return nil, invalid("一次最多操作 200 个插件。", "pluginIds", "超过上限")
	}
	seen := map[string]bool{}
	args := []any{r.UserID}
	for _, v := range ids {
		id, ok := v.(string)
		if !ok {
			return nil, invalid("pluginIds 必须是字符串数组。", "pluginIds", "类型不正确")
		}
		if !seen[id] {
			seen[id] = true
			args = append(args, id)
		}
	}
	where := ` WHERE user_id=? AND plugin_id IN (` + placeholders(len(seen)) + `)`
	var affected int64
	err := core.Transaction(r, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM plugin_favorites`+where, args...).Scan(&n); err != nil {
			return err
		}
		if n != len(seen) {
			return invalid("部分插件不在你的收藏里。", "pluginIds", "包含未收藏的插件")
		}
		q := `DELETE FROM plugin_favorites`
		if action == "move" {
			folder := text(b["folderId"])
			if folder == "" {
				return invalid("请选择目标收藏夹。", "folderId", "必填")
			}
			owned, err := exists(tx, `SELECT 1 FROM favorite_folders WHERE id=? AND user_id=? AND target_kind='plugin'`, folder, r.UserID)
			if err != nil {
				return err
			}
			if !owned {
				return invalid("目标收藏夹不存在。", "folderId", "未知收藏夹")
			}
			q = `UPDATE plugin_favorites SET folder_id=?`
			args = append([]any{folder}, args...)
		}
		res, err := tx.Exec(q+where, args...)
		if err != nil {
			return err
		}
		affected, err = res.RowsAffected()
		return err
	})
	return M{"affected": affected}, err
}
