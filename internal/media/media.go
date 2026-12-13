package media

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"regexp"
	"review/internal/core"
	"strconv"
	"strings"
)

type M = core.M
type queryer interface{ QueryRow(string, ...any) *sql.Row }

func Register(a *core.App) {
	a.Handle("GET /media/{attachmentId}/{variantKey}", core.Public, serve)
	a.Handle("GET /api/attachments/{attachmentId}", core.User, getAttachment)
	a.Handle("PUT /api/attachments/{attachmentId}/file", core.User, upload)
	a.Handle("POST /api/drafts/{draftId}/attachments", core.User, registerAttachment)
	a.Handle("POST /api/imports/author", core.User, createAuthor)
	a.Handle("GET /api/imports/author/{batchId}", core.User, getBatch)
	a.Handle("POST /api/imports/author/{batchId}/chunk", core.User, chunk)
	a.Handle("POST /api/imports/author/{batchId}/finish", core.User, finish)
	a.Handle("POST /api/imports/author/{batchId}/finalize", core.User, finalize)
	a.Handle("POST /api/admin/imports", core.Admin, createAdmin)
	a.Handle("POST /api/admin/imports/{batchId}/run", core.Admin, run)
}

func setting(q queryer, key string, defaultValue int) (int, error) {
	var value string
	err := q.QueryRow(`SELECT value FROM site_settings WHERE key=?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return defaultValue, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return defaultValue, nil
	}
	if strings.HasPrefix(key, "media.") {
		n = min(defaultValue, n)
	}
	return n, nil
}
func checkDraft(q queryer, id, user string) error {
	var owner string
	err := q.QueryRow(`SELECT owner_id FROM content_drafts WHERE id=? AND deleted_at IS NULL`, id).Scan(&owner)
	if err == sql.ErrNoRows {
		return core.Missing()
	}
	if err != nil {
		return err
	}
	if user != owner {
		return core.Forbidden()
	}
	return nil
}
func registerAttachment(r *core.Request) (any, error) {
	var b struct{ OriginalFilename string }
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(b.OriginalFilename)
	if name == "" {
		return nil, core.Invalid("缺少文件名。")
	}
	id := core.ID()
	draft := r.Param("draftId")
	err := core.Transaction(r, func(tx *sql.Tx) error {
		if err := checkDraft(tx, draft, r.UserID); err != nil {
			return err
		}
		limit, err := setting(tx, "media.max_images_per_review", 20)
		if err != nil {
			return err
		}
		var count int
		if err = tx.QueryRow(`SELECT count(*) FROM attachments WHERE uploaded_by=? AND processing_state<>'failed' AND created_at >= (SELECT created_at FROM content_drafts WHERE id=?)`, r.UserID, draft).Scan(&count); err != nil {
			return err
		}
		if count >= limit {
			return core.Invalid(fmt.Sprintf("每篇评测最多 %d 张图片（含封面），当前已有 %d 张。", limit, count))
		}
		_, err = tx.Exec(`INSERT INTO attachments(id,uploaded_by,original_filename,created_at) VALUES(?,?,?,?)`, id, r.UserID, name, core.Now())
		return err
	})
	if err != nil {
		return nil, err
	}
	v, err := attachment(r, id)
	if err != nil {
		return nil, err
	}
	return r.JSON(201, v)
}
func getAttachment(r *core.Request) (any, error) { return attachment(r, r.Param("attachmentId")) }
func attachment(r *core.Request, id string) (M, error) {
	var user, name, state string
	var created int64
	var code, file, key, url *string
	var ready, w, h *int64
	err := r.DB.QueryRow(`SELECT a.uploaded_by,a.original_filename,a.processing_state,a.created_at,a.last_error_code,a.ready_at,f.id,f.variant_key,f.width,f.height FROM attachments a LEFT JOIN attachment_files f ON f.attachment_id=a.id AND a.processing_state='ready' AND f.processing_state='ready' AND f.variant_role='display' WHERE a.id=?`, id).Scan(&user, &name, &state, &created, &code, &ready, &file, &key, &w, &h)
	if err == sql.ErrNoRows {
		return nil, core.Missing()
	}
	if err != nil {
		return nil, err
	}
	if user != r.UserID {
		return nil, core.Forbidden()
	}
	if key != nil {
		s := "/media/" + id + "/" + *key
		url = &s
	}
	return M{"attachmentId": id, "processingState": state, "lastErrorCode": code, "originalFilename": name, "createdAt": created, "readyAt": ready, "displayFileId": file, "displayUrl": url, "width": w, "height": h}, nil
}

func (p picture) save(tx *sql.Tx, now int64) error {
	for _, f := range p.files {
		_, err := tx.Exec(`INSERT INTO attachment_files(id,attachment_id,variant_key,variant_role,mime_type,byte_size,width,height,content_hash,processing_state,created_at) VALUES(?,?,?,?,?,?,?,?,?,'ready',?)`, f.id, p.id, path.Base(f.key), f.role(), f.mime, f.size, f.w, f.h, f.hash, now)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO attachment_blobs(id,file_id,storage_key,byte_size,content_hash,verified_at,created_at) VALUES(?,?,?,?,?,?,?)`, core.ID(), f.id, f.key, f.size, f.hash, now, now)
		if err != nil {
			return err
		}
	}
	_, err := tx.Exec(`UPDATE attachments SET processing_state='ready',ready_at=? WHERE id=?`, now, p.id)
	return err
}

var safeID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

func upload(r *core.Request) (any, error) {
	id := r.Param("attachmentId")
	if !safeID.MatchString(id) {
		return nil, core.Missing()
	}
	view, err := attachment(r, id)
	if err != nil {
		return nil, err
	}
	cover := r.Query("usage") == "cover" && r.R.URL.Query().Has("draftId")
	draft := r.Query("draftId")
	if cover {
		if err = checkDraft(r.DB, draft, r.UserID); err != nil {
			return nil, err
		}
	}
	limit, err := setting(r.DB, "media.max_image_bytes", maxBytes)
	if err != nil {
		return nil, err
	}
	if r.R.ContentLength > int64(limit) {
		return nil, core.Invalid("单张图片超过大小限制。")
	}
	b, err := io.ReadAll(http.MaxBytesReader(r.W, r.R.Body, int64(limit)))
	if err != nil {
		return nil, core.Invalid("图片超过大小限制或接收失败。")
	}
	res, err := r.DB.Exec(`UPDATE attachments SET processing_state='processing',last_error_code=NULL WHERE id=? AND uploaded_by=? AND processing_state IN ('pending','failed')`, id, r.UserID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, core.Conflict("该附件正在处理或已经接收完成，不能覆盖。")
	}
	p, code, err := prepare(r, id, view["originalFilename"].(string), b)
	if err == nil {
		code = "storage_error"
		err = core.Transaction(r, func(tx *sql.Tx) error {
			if err := p.save(tx, core.Now()); err != nil {
				return err
			}
			if !cover {
				return nil
			}
			if err := checkDraft(tx, draft, r.UserID); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM draft_attachment_links WHERE draft_id=? AND usage='cover'`, draft); err != nil {
				return err
			}
			_, err := tx.Exec(`INSERT INTO draft_attachment_links(draft_id,file_id,usage) VALUES(?,?,'cover')`, draft, p.files[1].id)
			return err
		})
		if err != nil {
			p.discard(r.App.MediaDir)
		}
	}
	if err != nil {
		if _, e := r.DB.Exec(`UPDATE attachments SET processing_state='failed',last_error_code=? WHERE id=? AND processing_state='processing'`, code, id); e != nil {
			return nil, e
		}
		return nil, err
	}
	return attachment(r, id)
}

const readable = `SELECT b.storage_key,f.mime_type,f.byte_size,f.content_hash FROM attachment_files f
 JOIN attachments a ON a.id=f.attachment_id JOIN attachment_blobs b ON b.file_id=f.id
 WHERE a.id=? AND f.variant_key=? AND f.variant_role=lower(f.variant_key) AND f.processing_state='ready' AND a.processing_state='ready'
 AND b.content_hash=f.content_hash AND b.byte_size=f.byte_size AND (a.uploaded_by=? OR (f.variant_role='display' AND (
 EXISTS(SELECT 1 FROM review_revision_attachment_links l JOIN review_revisions rv ON rv.id=l.review_revision_id
 JOIN reviews r ON r.id=rv.review_id AND r.published_revision_id=rv.id JOIN content_entities ce ON ce.id=r.id
 WHERE l.file_id=f.id AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL)
 OR (COALESCE((SELECT value FROM site_settings WHERE key='forum.enabled'),'true')='true' AND (
 EXISTS(SELECT 1 FROM forum_post_attachment_links l JOIN forum_posts p ON p.id=l.post_id JOIN forum_boards b ON b.id=p.board_id
 WHERE l.file_id=f.id AND p.status='published' AND p.review_state='published' AND b.status='active')
 OR EXISTS(SELECT 1 FROM forum_reply_attachment_links l JOIN forum_post_replies rr ON rr.id=l.reply_id JOIN forum_posts p ON p.id=rr.post_id JOIN forum_boards b ON b.id=p.board_id
 WHERE l.file_id=f.id AND rr.status='published' AND p.status='published' AND p.review_state='published' AND b.status='active'))))))`

func serve(r *core.Request) (any, error) {
	missing := func() (any, error) { http.Error(r.W, "Not Found", 404); return core.Written, nil }
	id, key := r.Param("attachmentId"), r.Param("variantKey")
	if !safeID.MatchString(id) || (key != "ORIGINAL" && key != "DISPLAY") {
		return missing()
	}
	var object, mime, hash string
	var size int
	err := r.DB.QueryRow(readable, id, key, r.UserID).Scan(&object, &mime, &size, &hash)
	if err == sql.ErrNoRows {
		return missing()
	}
	if err != nil {
		return nil, err
	}
	if object != "attachments/"+id+"/"+key || size > maxBytes {
		return missing()
	}
	root, err := os.OpenRoot(r.App.MediaDir)
	if err != nil {
		return missing()
	}
	defer root.Close()
	b, err := readObject(root, object, size)
	if err != nil || digest(b) != hash {
		return missing()
	}
	h := r.W.Header()
	h.Set("Content-Type", mime)
	h.Set("Content-Length", strconv.Itoa(size))
	h.Set("Cache-Control", "private, max-age=300")
	h.Set("Content-Disposition", "inline")
	r.W.WriteHeader(200)
	if r.R.Method != "HEAD" {
		_, _ = r.W.Write(b)
	}
	return core.Written, nil
}
