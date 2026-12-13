package member

import (
	"database/sql"
	"strings"

	"review/internal/core"
)

// Only these constants may be interpolated as SQL identifiers.
type favoriteKind struct{ kind, table, column string }

func parseKind(v any) (favoriteKind, error) {
	switch v {
	case nil, "", "plugin":
		return favoriteKind{"plugin", "plugin_favorites", "plugin_id"}, nil
	case "pack":
		return favoriteKind{"pack", "pack_favorites", "pack_id"}, nil
	case "post":
		return favoriteKind{"post", "post_favorites", "post_id"}, nil
	default:
		return favoriteKind{}, invalid("收藏类型不合法。", "kind", "必须是 plugin / pack / post")
	}
}
func (k favoriteKind) defaultFolder(tx *sql.Tx, user string) (string, error) {
	var id string
	err := tx.QueryRow(`SELECT id FROM favorite_folders WHERE user_id=? AND target_kind=? AND is_default=1`, user, k.kind).Scan(&id)
	if err == sql.ErrNoRows {
		id = core.ID()
		now := core.Now()
		_, err = tx.Exec(`INSERT INTO favorite_folders(id,user_id,name,target_kind,is_default,created_at,updated_at) VALUES(?,?,'默认收藏夹',?,1,?,?)`, id, user, k.kind, now, now)
	}
	if err == nil && k.kind == "plugin" {
		_, err = tx.Exec(`UPDATE plugin_favorites SET folder_id=? WHERE user_id=? AND folder_id IS NULL`, id, user)
	}
	return id, err
}

func listFolders(r *core.Request) (any, error)   { return readFavorites(r, false) }
func listFavorites(r *core.Request) (any, error) { return readFavorites(r, true) }
func readFavorites(r *core.Request, withItems bool) (any, error) {
	k, err := parseKind(r.Query("kind"))
	if err != nil {
		return nil, err
	}
	result := M{"kind": k.kind, "authenticated": r.UserID != "", "folders": []M{}}
	if withItems {
		result["plugins"], result["items"] = []M{}, []M{}
	}
	if r.UserID == "" {
		return result, nil
	}
	err = core.Transaction(r, func(tx *sql.Tx) error {
		if _, err := k.defaultFolder(tx, r.UserID); err != nil {
			return err
		}
		folders, err := list(tx, `SELECT f.id AS folderId,f.name,f.is_default AS isDefault,f.target_kind AS targetKind,f.created_at AS createdAt,
   (SELECT count(*) FROM `+k.table+` t WHERE t.folder_id=f.id AND t.user_id=f.user_id) AS count
   FROM favorite_folders f WHERE f.user_id=? AND f.target_kind=? ORDER BY f.is_default DESC,f.created_at,f.id`, r.UserID, k.kind)
		if err != nil {
			return err
		}
		for _, f := range folders {
			f["isDefault"] = f["isDefault"] == int64(1)
		}
		result["folders"] = folders
		if !withItems {
			return nil
		}
		// The legacy plugins field is returned even when the requested kind is pack or post.
		plugins, err := list(tx, `SELECT f.plugin_id AS pluginId,f.created_at AS createdAt,coalesce(f.folder_id,'') AS folderId,
   coalesce(ff.name,'默认收藏夹') AS folderName,p.display_name AS displayName,p.plugin_path AS pluginPath,
   r.full_name AS repositoryFullName,r.is_archived AS isArchived FROM plugin_favorites f
   JOIN plugins p ON p.id=f.plugin_id JOIN repositories r ON r.id=p.repository_id
   LEFT JOIN favorite_folders ff ON ff.id=f.folder_id AND ff.user_id=f.user_id
   WHERE f.user_id=? ORDER BY f.created_at DESC,f.plugin_id`, r.UserID)
		if err != nil {
			return err
		}
		for _, p := range plugins {
			p["isArchived"] = p["isArchived"] == int64(1)
		}
		result["plugins"] = plugins
		switch k.kind {
		case "post":
			result["items"], err = list(tx, postFavoritesSQL, r.UserID)
		case "pack":
			var items []M
			items, err = list(tx, packFavoritesSQL, r.UserID)
			for _, item := range items {
				for _, key := range []string{"withdrawn", "hidden", "hasPublicRelease"} {
					item[key] = item[key] == int64(1)
				}
			}
			result["items"] = items
		}
		return err
	})
	return result, err
}

const postFavoritesSQL = `SELECT f.post_id AS postId,f.created_at AS createdAt,p.title,p.status,p.reply_count AS replyCount,
 p.like_count AS likeCount,b.slug AS boardSlug,b.name AS boardName,u.nickname AS authorNickname,
 f.folder_id AS folderId,coalesce(ff.name,'默认收藏夹') AS folderName
 FROM post_favorites f JOIN forum_posts p ON p.id=f.post_id JOIN forum_boards b ON b.id=p.board_id
 JOIN users u ON u.id=p.author_id LEFT JOIN favorite_folders ff ON ff.id=f.folder_id AND ff.user_id=f.user_id
 WHERE f.user_id=? ORDER BY f.created_at DESC,f.post_id`

const packFavoritesSQL = `SELECT f.pack_id AS packId,f.created_at AS createdAt,l.release_number AS releaseNumber,
 coalesce(l.title,'（整合包暂无可公开版本）') AS title,u.nickname AS authorNickname,
 ce.withdrawn_at IS NOT NULL AS withdrawn,ce.hidden_at IS NOT NULL AS hidden,
 (l.release_number IS NOT NULL AND l.review_status='published' AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL) AS hasPublicRelease,
 (SELECT count(*) FROM plugin_pack_release_items i WHERE i.release_id=l.id) AS pluginCount,
 f.folder_id AS folderId,coalesce(ff.name,'默认收藏夹') AS folderName
 FROM pack_favorites f JOIN plugin_packs p ON p.id=f.pack_id JOIN users u ON u.id=p.author_id
 LEFT JOIN favorite_folders ff ON ff.id=f.folder_id AND ff.user_id=f.user_id
 LEFT JOIN plugin_pack_releases l ON l.id=(SELECT id FROM plugin_pack_releases WHERE pack_id=p.id ORDER BY release_number DESC,submitted_at DESC LIMIT 1)
 LEFT JOIN content_entities ce ON ce.id=l.id WHERE f.user_id=? ORDER BY f.created_at DESC,f.pack_id`

func saveFolder(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	name, ok := b["name"].(string)
	if !ok {
		return nil, invalid("缺少收藏夹名称。", "name", "必填")
	}
	create := r.R.Method == "POST"
	id := r.Param("folderId")
	var k favoriteKind
	var err error
	if create {
		k, err = parseKind(b["kind"])
		if err != nil {
			return nil, err
		}
		id = core.ID()
	}
	name = strings.TrimSpace(name)
	if name == "" || jsLen(name) > 40 {
		return nil, invalid("收藏夹名称需为 1-40 个字。", "name", "长度不合法")
	}
	out := M{"folderId": id, "name": name}
	err = core.Transaction(r, func(tx *sql.Tx) error {
		if create {
			if _, err := k.defaultFolder(tx, r.UserID); err != nil {
				return err
			}
		} else {
			err := tx.QueryRow(`SELECT target_kind FROM favorite_folders WHERE id=? AND user_id=?`, id, r.UserID).Scan(&k.kind)
			if err == sql.ErrNoRows {
				return unavailable("收藏夹不存在或不可访问。")
			}
			if err != nil {
				return err
			}
		}
		dupe, err := exists(tx, `SELECT 1 FROM favorite_folders WHERE user_id=? AND target_kind=? AND name=? AND id<>?`, r.UserID, k.kind, name, id)
		if err != nil {
			return err
		}
		if dupe {
			return invalid("同名收藏夹已存在。", "name", "重名")
		}
		now := core.Now()
		if create {
			out["count"], out["isDefault"], out["targetKind"], out["createdAt"] = 0, false, k.kind, now
			_, err = tx.Exec(`INSERT INTO favorite_folders(id,user_id,name,target_kind,is_default,created_at,updated_at) VALUES(?,?,?,?,0,?,?)`, id, r.UserID, name, k.kind, now, now)
		} else {
			_, err = tx.Exec(`UPDATE favorite_folders SET name=?,updated_at=? WHERE id=? AND user_id=?`, name, now, id, r.UserID)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if create {
		return r.JSON(201, out)
	}
	return out, nil
}

func deleteFolder(r *core.Request) (any, error) {
	id := r.Param("folderId")
	var moved int64
	err := core.Transaction(r, func(tx *sql.Tx) error {
		var kind string
		var def bool
		err := tx.QueryRow(`SELECT target_kind,is_default FROM favorite_folders WHERE id=? AND user_id=?`, id, r.UserID).Scan(&kind, &def)
		if err == sql.ErrNoRows {
			return unavailable("收藏夹不存在或不可访问。")
		}
		if err != nil {
			return err
		}
		if def {
			return invalid("默认收藏夹不能删除。", "folderId", "默认夹不可删")
		}
		k, err := parseKind(kind)
		if err != nil {
			return err
		}
		fallback, err := k.defaultFolder(tx, r.UserID)
		if err != nil {
			return err
		}
		res, err := tx.Exec(`UPDATE `+k.table+` SET folder_id=? WHERE user_id=? AND folder_id=?`, fallback, r.UserID, id)
		if err != nil {
			return err
		}
		moved, err = res.RowsAffected()
		if err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM favorite_folders WHERE id=? AND user_id=?`, id, r.UserID)
		return err
	})
	return M{"folderId": id, "moved": moved}, err
}
