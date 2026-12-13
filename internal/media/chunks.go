package media

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"review/internal/core"
	"strconv"
	"strings"
)

const maxChunk = 8 << 20
const leaseMS = 300_000
const absoluteMS = 1_800_000

type part struct {
	Offset int `json:"offset"`
	Size   int `json:"size"`
}

func input(q queryer, batch, id string) (inputFile, error) {
	f := inputFile{ID: id}
	if !safeID.MatchString(batch) || !safeID.MatchString(id) {
		return f, core.Missing()
	}
	err := q.QueryRow(`SELECT upload_state,received_byte_size,declared_byte_size,declared_sha256 FROM batch_input_files WHERE batch_id=? AND id=?`, batch, id).Scan(&f.State, &f.Received, &f.Size, &f.Hash)
	if err == sql.ErrNoRows {
		err = core.Missing()
	}
	return f, err
}
func (f inputFile) conflict(msg, attempt string) error {
	c := M{"inputId": f.ID, "received": f.Received, "declared": f.Size}
	if attempt != "" {
		c["attemptId"] = attempt
	}
	return &core.Error{Status: 409, Code: "version_conflict", Message: msg, Context: c}
}
func keyFor(batch, id string, offset int) string {
	return "imports/" + batch + "/" + id + "/" + strconv.Itoa(offset)
}

func chunk(r *core.Request) (any, error) {
	if _, _, err := own(r); err != nil {
		return nil, err
	}
	var b struct {
		InputID, AttemptID string
		Offset             *int
		Base64             string
	}
	// The ordinary JSON reader caps the body at 2 MiB. Eight MiB of base64
	// expands to 11,184,812 bytes, excluding metadata.
	d := json.NewDecoder(http.MaxBytesReader(r.W, r.R.Body, 12<<20))
	if d.Decode(&b) != nil || d.Decode(new(any)) != io.EOF || b.Offset == nil || *b.Offset < 0 || strings.TrimSpace(b.InputID) == "" {
		return nil, core.Invalid("分片内容或续传位置不合法。")
	}
	data, err := base64.StdEncoding.DecodeString(b.Base64)
	if err != nil || len(data) == 0 || len(data) > maxChunk {
		return nil, core.Invalid("分片必须为有效的 Base64 字符串，单片最多 8MB。")
	}
	batch := r.Param("batchId")
	offset := *b.Offset
	attempt := strings.TrimSpace(b.AttemptID)
	root, err := writeRoot(r.App.MediaDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	tmp, err := stage(root, data)
	if err != nil {
		return nil, err
	}
	defer root.Remove(tmp)
	var result M
	var expired error
	err = core.Transaction(r, func(tx *sql.Tx) error {
		f, e := input(tx, batch, b.InputID)
		if e != nil {
			return e
		}
		if f.State != "pending" {
			return f.conflict("这个文件已经结束接收。", "")
		}
		if offset != f.Received {
			return f.conflict("收到的位置与已接收字节不一致，请从断点继续。", "")
		}
		if len(data) > f.Size-offset {
			return core.Invalid("这一片会让文件超过声明大小。")
		}
		now := core.Now()
		deadline := now + absoluteMS
		if _, e = tx.Exec(`UPDATE batch_input_upload_attempts SET result='expired',finished_at=? WHERE input_id=? AND result='in_progress' AND (lease_expires_at<? OR absolute_deadline_at<?)`, now, f.ID, now, now); e != nil {
			return e
		}
		if attempt == "" {
			var live string
			e = tx.QueryRow(`SELECT id FROM batch_input_upload_attempts WHERE input_id=? AND result='in_progress'`, f.ID).Scan(&live)
			if e == nil {
				return f.conflict("这个文件已有进行中的上传，请继续用它或等租约过期。", live)
			}
			if e != sql.ErrNoRows {
				return e
			}
			attempt = core.ID()
			_, e = tx.Exec(`INSERT INTO batch_input_upload_attempts(id,batch_id,input_id,attempt_number,lease_owner,lease_expires_at,absolute_deadline_at,last_transfer_at,observed_byte_size,started_at) SELECT ?,batch_id,id,attempt_counter+1,?,?,?,?,received_byte_size,? FROM batch_input_files WHERE id=?`, attempt, r.UserID, now+leaseMS, deadline, now, now, f.ID)
			if e != nil {
				return e
			}
			if _, e = tx.Exec(`UPDATE batch_input_files SET attempt_counter=attempt_counter+1 WHERE id=?`, f.ID); e != nil {
				return e
			}
		} else {
			var user, state string
			e = tx.QueryRow(`SELECT lease_owner,result,absolute_deadline_at FROM batch_input_upload_attempts WHERE id=? AND input_id=? AND batch_id=?`, attempt, f.ID, batch).Scan(&user, &state, &deadline)
			if e == sql.ErrNoRows {
				return core.Missing()
			}
			if e != nil {
				return e
			}
			if user != r.UserID {
				return core.Forbidden()
			}
			if state != "in_progress" {
				expired = f.conflict("这次上传尝试已经结束，请新建尝试后从断点继续。", "")
				return nil
			}
		}
		received := offset + len(data)
		if _, e = tx.Exec(`UPDATE batch_input_upload_attempts SET chunk_manifest=json_insert(chunk_manifest,'$[#]',json_object('offset',?,'size',?)),observed_byte_size=?,last_transfer_at=?,lease_expires_at=? WHERE id=?`, offset, len(data), received, now, min(now+leaseMS, deadline), attempt); e != nil {
			return e
		}
		if _, e = tx.Exec(`UPDATE batch_input_files SET received_byte_size=?,state_version=state_version+1,updated_at=? WHERE id=?`, received, now, f.ID); e != nil {
			return e
		}
		result = M{"inputId": f.ID, "attemptId": attempt, "received": received, "declared": f.Size, "uploadState": "pending"}
		return install(root, tmp, keyFor(batch, f.ID, offset))
	})
	if err != nil {
		return nil, err
	}
	return result, expired
}

var errMissing = errors.New("分片读回失败，请重试该文件。")
var errDigest = errors.New("文件内容与声明摘要不一致，请重新选择该文件。")

// All attempts share the offset namespace. Both finish and finalize verify the
// exact byte sequence, so damaged storage cannot silently produce a draft.
func assembled(r *core.Request, f inputFile) ([]byte, error) {
	batch := r.Param("batchId")
	if !safeID.MatchString(batch) || !safeID.MatchString(f.ID) {
		return nil, errMissing
	}
	root, err := os.OpenRoot(r.App.MediaDir)
	if err != nil {
		return nil, errMissing
	}
	defer root.Close()
	rows, err := r.DB.Query(`SELECT chunk_manifest FROM batch_input_upload_attempts WHERE batch_id=? AND input_id=? ORDER BY attempt_number`, batch, f.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var buf bytes.Buffer
	for rows.Next() {
		var parts []part
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if json.Unmarshal(raw, &parts) != nil {
			return nil, errMissing
		}
		for _, c := range parts {
			if c.Offset != buf.Len() || c.Size <= 0 || c.Size > maxChunk || c.Size > f.Size-c.Offset {
				return nil, errMissing
			}
			b, e := readObject(root, keyFor(batch, f.ID, c.Offset), c.Size)
			if e != nil {
				return nil, errMissing
			}
			buf.Write(b)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if buf.Len() != f.Size {
		return nil, errMissing
	}
	if digest(buf.Bytes()) != f.Hash {
		return nil, errDigest
	}
	return buf.Bytes(), nil
}
func finish(r *core.Request) (any, error) {
	if _, _, err := own(r); err != nil {
		return nil, err
	}
	var b struct{ InputID, AttemptID string }
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	if strings.TrimSpace(b.InputID) == "" || strings.TrimSpace(b.AttemptID) == "" {
		return nil, core.Invalid("缺少文件标识或上传尝试标识。")
	}
	batch := r.Param("batchId")
	f, err := input(r.DB, batch, b.InputID)
	if err != nil {
		return nil, err
	}
	result := M{"inputId": f.ID, "uploadState": "ready", "issues": []string{}}
	if f.State == "ready" {
		return result, nil
	}
	var state, user string
	var observed int
	err = r.DB.QueryRow(`SELECT result,lease_owner,observed_byte_size FROM batch_input_upload_attempts WHERE id=? AND input_id=? AND batch_id=?`, b.AttemptID, f.ID, batch).Scan(&state, &user, &observed)
	if err == sql.ErrNoRows {
		return nil, core.Missing()
	}
	if err != nil {
		return nil, err
	}
	if user != r.UserID {
		return nil, core.Forbidden()
	}
	if state != "in_progress" || f.State != "pending" {
		return nil, f.conflict("这次上传尝试已经结束。", "")
	}
	if observed != f.Size || f.Received != f.Size {
		return nil, f.conflict("还有字节没传完，不能结束。", b.AttemptID)
	}
	_, verify := assembled(r, f)
	var code any
	status := "ok"
	upload := "ready"
	now := core.Now()
	var hash, received any = f.Hash, now
	if verify != nil {
		switch verify {
		case errMissing:
			code = "chunk_missing"
		case errDigest:
			code = "digest_mismatch"
		default:
			return nil, verify
		}
		status = "failed"
		upload = "failed"
		hash = nil
		received = nil
		result["uploadState"] = upload
		result["issues"] = []string{verify.Error()}
	}
	err = core.Transaction(r, func(tx *sql.Tx) error {
		res, e := tx.Exec(`UPDATE batch_input_upload_attempts SET result=?,error_code=?,finished_at=? WHERE id=? AND result='in_progress'`, status, code, now, b.AttemptID)
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return f.conflict("这次上传尝试已经结束。", "")
		}
		_, e = tx.Exec(`UPDATE batch_input_files SET upload_state=?,received_sha256=?,received_at=?,updated_at=?,state_version=state_version+1 WHERE id=?`, upload, hash, received, now, f.ID)
		return e
	})
	return result, err
}
