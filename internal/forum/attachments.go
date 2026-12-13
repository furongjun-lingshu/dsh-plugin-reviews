package forum

import (
	"database/sql"
	"review/internal/core"
)

// This endpoint only reserves an attachment ID. Bytes and processing go through
// the shared media API, and only a ready display variant can be linked below.
func registerAttachment(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	name := str(body["originalFilename"])
	if name == "" {
		return nil, core.Invalid("缺少文件名。")
	}
	return transact(r, 201, func(tx *sql.Tx) (M, error) {
		limit, err := setting(tx, "media.max_images_per_review", 9)
		if err != nil {
			return nil, err
		}
		now := core.Now()
		var recent int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM attachments WHERE uploaded_by=? AND processing_state<>'failed' AND created_at>=?`, r.UserID, now-7200000).Scan(&recent); err != nil {
			return nil, err
		}
		if recent >= min(limit, 9)*5 {
			return nil, core.Invalid("短时间内上传的图片太多了，请稍后再试。")
		}
		id := core.ID()
		_, err = tx.Exec(`INSERT INTO attachments(id,uploaded_by,original_filename,processing_state,created_at) VALUES(?,?,?,'pending',?)`, id, r.UserID, name, now)
		return M{"attachmentId": id, "uploadUrl": "/api/attachments/" + id + "/file"}, err
	})
}

func fileInput(body M) ([]string, bool, error) {
	raw, ok := body["attachmentIds"]
	if !ok {
		raw, ok = body["fileIds"]
	}
	if raw == nil {
		return nil, ok, nil
	}
	values, valid := raw.([]any)
	if !valid {
		return nil, true, core.Invalid("附件列表格式不对。")
	}
	ids := []string{}
	seen := map[string]bool{}
	for _, v := range values {
		id, _ := v.(string)
		if id == "" {
			return nil, true, core.Invalid("附件标识不合法。")
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids, true, nil
}

const (
	postLink  = `INSERT INTO forum_post_attachment_links(post_id,file_id,created_at) VALUES(?,?,?)`
	replyLink = `INSERT INTO forum_reply_attachment_links(reply_id,file_id,created_at) VALUES(?,?,?)`
	draftLink = `INSERT INTO forum_post_draft_attachment_links(draft_id,file_id,created_at) VALUES(?,?,?)`
)

func attach(tx *sql.Tx, insert, target, owner string, ids []string, now int64) error {
	seen := map[string]bool{}
	for _, id := range ids {
		// File IDs take precedence over attachment IDs in the event of a collision.
		var file, uploader, variant, fileState, attachmentState string
		err := tx.QueryRow(`SELECT f.id,a.uploaded_by,f.variant_role,f.processing_state,a.processing_state
 FROM attachment_files f JOIN attachments a ON f.attachment_id=a.id
 WHERE f.id=? OR (f.attachment_id=? AND f.variant_role='display') ORDER BY f.id=? DESC LIMIT 1`, id, id, id).Scan(&file, &uploader, &variant, &fileState, &attachmentState)
		if err == sql.ErrNoRows {
			return core.Invalid("附件不存在或已失效。")
		}
		if err != nil {
			return err
		}
		if fileState != "ready" || attachmentState != "ready" {
			return core.Invalid("图片还没处理好，请稍后再试。")
		}
		if uploader != owner {
			return core.Forbidden()
		}
		if variant != "display" {
			return core.Invalid("原图不能直接引用，请使用展示图。")
		}
		if seen[file] {
			continue
		}
		seen[file] = true
		if len(seen) > 9 {
			return core.Invalid("最多只能带 9 张图片。")
		}
		if _, err = tx.Exec(insert, target, file, now); err != nil {
			return err
		}
	}
	return nil
}
