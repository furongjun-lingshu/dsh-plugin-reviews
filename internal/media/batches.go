package media

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"path"
	"review/internal/core"
	"strings"
)

// Callers only pass JSON scalars, slices, and records with no cyclic fields.
func encoded(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		panic(err)
	}
	return strings.TrimSuffix(b.String(), "\n")
}
func record(tx *sql.Tx, r *core.Request, id, action, key, reason string, snapshot, changes M) error {
	kind := "user"
	if strings.HasPrefix(action, "plugin.") {
		kind = "admin"
	}
	_, err := tx.Exec(`INSERT INTO operation_records(id,action_type,operation_key,actor_kind,actor_user_id,target_type,target_id,target_snapshot,changes,reason,request_reference,created_at) VALUES(?,?,?,?,?,'import_batch',?,?,?,?,?,?)`, core.ID(), action, key, kind, r.UserID, id, encoded(snapshot), encoded(changes), reason, r.RequestID, core.Now())
	return err
}
func batch(tx *sql.Tx, r *core.Request, kind, mode, key, hash string, manifest M) (string, bool, error) {
	var id, prior, typ, oldMode string
	err := tx.QueryRow(`SELECT id,request_digest,batch_type,mode FROM batch_jobs WHERE requested_by=? AND request_key=?`, r.UserID, key).Scan(&id, &prior, &typ, &oldMode)
	if err == nil {
		if prior != hash || typ != kind || oldMode != mode {
			return "", false, core.Conflict("同一请求标识不能用于不同的导入清单。")
		}
		return id, false, nil
	}
	if err != sql.ErrNoRows {
		return "", false, err
	}
	id = core.ID()
	_, err = tx.Exec(`INSERT INTO batch_jobs(id,requested_by,batch_type,mode,request_key,request_digest,input_manifest,created_at) VALUES(?,?,?,?,?,?,?,?)`, id, r.UserID, kind, mode, key, hash, encoded(manifest), core.Now())
	return id, true, err
}
func newItem(tx *sql.Tx, batch, key string, pos int, meta any) (string, error) {
	id := core.ID()
	now := core.Now()
	_, err := tx.Exec(`INSERT INTO batch_job_items(id,batch_id,item_key,position,input_metadata,issues,created_at,updated_at) VALUES(?,?,?,?,?,'[]',?,?)`, id, batch, key, pos, encoded(meta), now, now)
	return id, err
}

type declaration struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	Size *int   `json:"byteSize"`
	SHA  string `json:"sha256"`
}

func createAuthor(r *core.Request) (any, error) {
	var b struct {
		Inputs     []declaration
		RequestKey string
	}
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	if strings.TrimSpace(b.RequestKey) == "" || len(b.Inputs) == 0 {
		return nil, core.Invalid("缺少请求标识或文件清单。")
	}
	mdLimit, err := setting(r.DB, "imports.max_markdown_bytes", 512<<10)
	if err != nil {
		return nil, err
	}
	imgLimit, err := setting(r.DB, "media.max_image_bytes", maxBytes)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var paths []string
	md := 0
	for i := range b.Inputs {
		d := &b.Inputs[i]
		s := strings.ReplaceAll(d.Path, `\`, "/")
		if strings.ContainsAny(s, "\x00:") || strings.Contains("/"+s+"/", "/../") || strings.HasSuffix(s, "/") {
			return nil, core.Invalid("文件路径不合法。")
		}
		s = strings.TrimPrefix(path.Clean("/"+s), "/")
		if _, sub, ok := strings.Cut(s, "/"); ok {
			s = sub
		}
		if strings.TrimSpace(s) == "" || seen[s] {
			return nil, core.Invalid("文件名为空或重复：" + s)
		}
		seen[s] = true
		d.Path = s
		paths = append(paths, s)
		if d.Size == nil || *d.Size <= 0 {
			return nil, core.Invalid("文件大小不合法：" + s)
		}
		switch d.Kind {
		case "markdown":
			md++
			if *d.Size > mdLimit {
				return nil, core.Invalid("Markdown 超过单篇大小上限：" + s)
			}
		case "image":
			if *d.Size > imgLimit {
				return nil, core.Invalid("图片超过大小上限：" + s)
			}
		default:
			return nil, core.Invalid("文件类型不合法。")
		}
		if _, e := hex.DecodeString(d.SHA); e != nil || len(d.SHA) != 64 {
			return nil, core.Invalid("文件摘要不合法：" + s)
		}
		d.SHA = strings.ToLower(d.SHA)
	}
	if md == 0 {
		return nil, core.Invalid("没有选中 .md 文件。")
	}
	var id string
	total := len(paths)
	err = core.Transaction(r, func(tx *sql.Tx) error {
		var fresh bool
		var e error
		id, fresh, e = batch(tx, r, "review_import", "apply", b.RequestKey, core.Digest(encoded(b.Inputs)), M{"markdowns": md, "images": total - md, "paths": paths})
		if e != nil || !fresh {
			return e
		}
		now := core.Now()
		pos := 0
		for _, d := range b.Inputs {
			input := core.ID()
			_, e = tx.Exec(`INSERT INTO batch_input_files(id,batch_id,input_key,file_kind,relative_path,declared_byte_size,declared_sha256,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, input, id, d.Path, d.Kind, d.Path, *d.Size, d.SHA, now, now)
			if e != nil {
				return e
			}
			if d.Kind == "markdown" {
				item, e := newItem(tx, id, d.Path, pos, M{"path": d.Path, "source": "folder_import"})
				if e != nil {
					return e
				}
				pos++
				if _, e = tx.Exec(`INSERT INTO batch_item_input_links(batch_id,item_id,input_id,usage,created_at) VALUES(?,?,?,'source_markdown',?)`, id, item, input, now); e != nil {
					return e
				}
			}
		}
		return record(tx, r, id, "author.import.batch", r.UserID+":"+b.RequestKey, "作者启动文件夹导入（Markdown + 图片）", M{"markdowns": md, "images": total - md}, M{"total_inputs": total})
	})
	if err != nil {
		return nil, err
	}
	return r.JSON(201, M{"batchId": id, "inputs": total, "items": md})
}
func own(r *core.Request) (string, int64, error) {
	var owner, typ string
	var created int64
	err := r.DB.QueryRow(`SELECT requested_by,batch_type,created_at FROM batch_jobs WHERE id=?`, r.Param("batchId")).Scan(&owner, &typ, &created)
	if err == sql.ErrNoRows {
		return "", 0, core.Missing()
	}
	if err != nil {
		return "", 0, err
	}
	if owner != r.UserID && r.Role != "admin" {
		return "", 0, core.Forbidden()
	}
	if typ != "review_import" {
		return "", 0, core.Invalid("这不是作者导入批次。")
	}
	return owner, created, nil
}

type inputFile struct {
	ID       string `json:"inputId"`
	Path     string `json:"path"`
	Kind     string `json:"kind"`
	State    string `json:"uploadState"`
	Received int    `json:"receivedByteSize"`
	Size     int    `json:"declaredByteSize"`
	Hash     string `json:"-"`
}
type item struct {
	ID     string   `json:"itemId"`
	Key    string   `json:"itemKey"`
	State  string   `json:"state"`
	Draft  *string  `json:"draftId"`
	Issues []string `json:"issues"`
}

func loadBatch(r *core.Request) ([]inputFile, []item, error) {
	id := r.Param("batchId")
	inputs := []inputFile{}
	items := []item{}
	rows, err := r.DB.Query(`SELECT id,input_key,file_kind,upload_state,received_byte_size,declared_byte_size,declared_sha256 FROM batch_input_files WHERE batch_id=? ORDER BY file_kind,input_key`, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var f inputFile
		if err = rows.Scan(&f.ID, &f.Path, &f.Kind, &f.State, &f.Received, &f.Size, &f.Hash); err != nil {
			return nil, nil, err
		}
		inputs = append(inputs, f)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = r.DB.Query(`SELECT id,item_key,processing_state,draft_id,issues FROM batch_job_items WHERE batch_id=? ORDER BY position,id`, id)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var it item
		var raw string
		if err = rows.Scan(&it.ID, &it.Key, &it.State, &it.Draft, &raw); err != nil {
			return nil, nil, err
		}
		if json.Unmarshal([]byte(raw), &it.Issues) != nil || it.Issues == nil {
			it.Issues = []string{}
		}
		items = append(items, it)
	}
	return inputs, items, rows.Err()
}
func getBatch(r *core.Request) (any, error) {
	_, created, err := own(r)
	if err != nil {
		return nil, err
	}
	inputs, items, err := loadBatch(r)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{"done": 0, "pending": 0, "failed": 0, "total": len(items)}
	for _, it := range items {
		counts[it.State]++
	}
	return M{"batchId": r.Param("batchId"), "createdAt": created, "inputs": inputs, "items": items, "counts": counts}, nil
}
