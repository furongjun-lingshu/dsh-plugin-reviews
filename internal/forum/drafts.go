package forum

import (
	"database/sql"
	"strings"

	"review/internal/core"
)

// Limit the drafts before joining their images. A draft with nine links still
// counts as one item; count(*) over() reports the real total even at the cap.
func readDrafts(db connection, user, id string) ([]M, int, error) {
	where, args := "d.author_id=?", []any{user}
	if id != "" {
		where += " AND d.id=?"
		args = append(args, id)
	}
	rows, err := db.Query(`WITH selected AS (SELECT d.*,COUNT(*) OVER() AS total FROM forum_post_drafts d WHERE `+where+`
 ORDER BY d.updated_at DESC,d.id DESC LIMIT 100)
 SELECT d.id,d.board_id,b.slug,b.name,d.title,d.body_md,d.created_at,d.updated_at,d.total,l.file_id
 FROM selected d JOIN forum_boards b ON b.id=d.board_id LEFT JOIN forum_post_draft_attachment_links l ON l.draft_id=d.id
 ORDER BY d.updated_at DESC,d.id DESC,l.created_at,l.file_id`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := []M{}
	total := 0
	var current M
	for rows.Next() {
		var draftID, boardID, slug, name, title, body string
		var created, updated int64
		var file *string
		if err := rows.Scan(&draftID, &boardID, &slug, &name, &title, &body, &created, &updated, &total, &file); err != nil {
			return nil, 0, err
		}
		if current["draftId"] != draftID {
			current = M{"draftId": draftID, "boardId": boardID, "boardSlug": slug, "boardName": name, "title": title, "bodyMd": body, "createdAt": created, "updatedAt": updated, "fileIds": []string{}}
			items = append(items, current)
		}
		if file != nil {
			current["fileIds"] = append(current["fileIds"].([]string), *file)
		}
	}
	return items, total, rows.Err()
}
func readDraft(db connection, user, id string) (M, error) {
	items, _, err := readDrafts(db, user, id)
	if err != nil {
		return nil, err
	}
	if id == "" || len(items) == 0 {
		return nil, core.Invalid("草稿不存在。")
	}
	return items[0], nil
}
func listDrafts(r *core.Request) (any, error) {
	items, total, err := readDrafts(r.DB, r.UserID, "")
	return M{"items": items, "total": total}, err
}
func getDraft(r *core.Request) (any, error) { return readDraft(r.DB, r.UserID, r.Param("draftId")) }
func saveDraft(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	id := r.Param("draftId")
	if id == "" {
		id, _ = body["draftId"].(string)
	}
	created := id == ""
	status := 200
	if created {
		status = 201
		id = core.ID()
	}
	return transact(r, status, func(tx *sql.Tx) (M, error) {
		var boardID, title, text string
		if !created {
			err := tx.QueryRow(`SELECT board_id,title,body_md FROM forum_post_drafts WHERE id=? AND author_id=?`, id, r.UserID).Scan(&boardID, &title, &text)
			if err == sql.ErrNoRows {
				return nil, core.Invalid("草稿不存在。")
			}
			if err != nil {
				return nil, err
			}
		}
		if s := str(body["boardId"]); s != "" {
			boardID = s
		}
		if boardID == "" {
			return nil, core.Invalid("请先选择分区。")
		}
		var exists bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM forum_boards WHERE id=?)`, boardID).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, core.Invalid("分区不存在。")
		}
		if s, ok := body["title"].(string); ok {
			title = strings.TrimSpace(s)
		}
		if s, ok := body["bodyMd"].(string); ok {
			text = strings.TrimSpace(s)
		}
		if err := checkText(title, "标题", 120, false); err != nil {
			return nil, err
		}
		if err := checkText(text, "正文", 20000, false); err != nil {
			return nil, err
		}
		ids, replace, err := fileInput(body)
		if err != nil {
			return nil, err
		}
		now := core.Now()
		if created {
			var count int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM forum_post_drafts WHERE author_id=?`, r.UserID).Scan(&count); err != nil {
				return nil, err
			}
			if count >= 100 {
				return nil, core.Invalid("草稿最多 100 条，请先删除不用的草稿再新建。")
			}
			_, err = tx.Exec(`INSERT INTO forum_post_drafts(id,author_id,board_id,title,body_md,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, id, r.UserID, boardID, title, text, now, now)
		} else {
			_, err = tx.Exec(`UPDATE forum_post_drafts SET board_id=?,title=?,body_md=?,updated_at=? WHERE id=? AND author_id=?`, boardID, title, text, now, id, r.UserID)
		}
		if err != nil {
			return nil, err
		}
		if replace {
			if _, err = tx.Exec(`DELETE FROM forum_post_draft_attachment_links WHERE draft_id=?`, id); err != nil {
				return nil, err
			}
			if err = attach(tx, draftLink, id, r.UserID, ids, now); err != nil {
				return nil, err
			}
		}
		return M{"draftId": id, "created": created}, nil
	})
}

// Only called after readDraft has checked ownership in the same transaction.
func removeDraft(tx *sql.Tx, user, id string) error {
	if _, err := tx.Exec(`DELETE FROM forum_post_draft_attachment_links WHERE draft_id=?`, id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM forum_post_drafts WHERE id=? AND author_id=?`, id, user)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return core.Invalid("草稿不存在。")
	}
	return nil
}
func deleteDraft(r *core.Request) (any, error) {
	id := r.Param("draftId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		if _, err := readDraft(tx, r.UserID, id); err != nil {
			return nil, err
		}
		return M{"deleted": true}, removeDraft(tx, r.UserID, id)
	})
}
func publishDraft(r *core.Request) (any, error) {
	id := r.Param("draftId")
	return transact(r, 201, func(tx *sql.Tx) (M, error) {
		draft, err := readDraft(tx, r.UserID, id)
		if err != nil {
			return nil, err
		}
		result, err := insertPost(tx, r, str(draft["boardSlug"]), str(draft["title"]), str(draft["bodyMd"]), draft["fileIds"].([]string))
		if err != nil {
			return nil, err
		}
		return result, removeDraft(tx, r.UserID, id)
	})
}
