package media

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"regexp"
	"review/internal/core"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	imageRef   = regexp.MustCompile(`!\[[^\]\n]*\]\(\s*(?:<([^>\n]+)>|([^\s<)]+))[^)\n]*\)`)
	external   = regexp.MustCompile(`(?i)^(?:[a-z][a-z0-9+.-]*:|/|#)`)
	ticks      = regexp.MustCompile("`+")
	fence      = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
	heading    = regexp.MustCompile(`(?m)^#{1,2}[ \t]+(.+)$`)
	paragraphs = regexp.MustCompile(`\n{2,}`)
	suffix     = regexp.MustCompile(`(?i)\.(md|markdown|txt)$`)
)

// Preserve byte offsets in the original Markdown when masking code examples.
func maskCode(md string) []byte {
	b := []byte(md)
	var mark string
	at := 0
	for line := range strings.SplitAfterSeq(md, "\n") {
		if mark != "" {
			clear(b[at : at+len(line)])
			if strings.HasPrefix(strings.TrimSpace(line), mark) && strings.Trim(strings.TrimSpace(line), mark[:1]) == "" {
				mark = ""
			}
		} else if m := fence.FindStringSubmatch(line); m != nil {
			mark = m[1]
			clear(b[at : at+len(line)])
		}
		at += len(line)
	}
	runs := ticks.FindAllIndex(b, -1)
	next := make([]int, len(runs))
	last := map[int]int{}
	for i := len(runs) - 1; i >= 0; i-- {
		n := runs[i][1] - runs[i][0]
		next[i] = last[n]
		last[n] = i
	}
	for i := 0; i < len(runs); i++ {
		if j := next[i]; j > i {
			clear(b[runs[i][0]:runs[j][1]])
			i = j
		}
	}
	return b
}

type index struct{ byPath, byName map[string]inputFile }

func (idx index) match(source, ref string) inputFile {
	raw, _, _ := strings.Cut(ref, "?")
	raw, _, _ = strings.Cut(raw, "#")
	if decoded, e := url.PathUnescape(raw); e == nil {
		raw = decoded
	}
	relative := strings.TrimPrefix(path.Join("/", path.Dir(source), strings.ReplaceAll(raw, `\`, "/")), "/")
	key := strings.ToLower(relative)
	if f, ok := idx.byPath[key]; ok {
		return f
	}
	return idx.byName[path.Base(key)]
}
func payload(key, md string) string {
	title := suffix.ReplaceAllString(path.Base(key), "")
	if m := heading.FindStringSubmatch(md); m != nil {
		title = strings.TrimSpace(m[1])
	}
	t := []rune(title)
	title = string(t[:min(len(t), 80)])
	var body []M
	for i, seg := range paragraphs.Split(md, -1) {
		body = append(body, M{"key": "p" + strconv.Itoa(i), "markdown": seg})
	}
	raw, _ := json.Marshal(M{"title": title, "pluginId": nil, "pluginVersion": M{"kind": "unknown"}, "dshVersion": M{"kind": "unknown"}, "body": body, "verdict": nil, "evidence": []any{}, "assessmentLevel": nil})
	return string(raw)
}

var errTaken = errors.New("item already processed")

func importDraft(r *core.Request, owner string, it item, source inputFile, idx index, limit int) ([]string, error) {
	issues := []string{}
	raw, e := assembled(r, source)
	if e != nil {
		return issues, e
	}
	if !utf8.Valid(raw) {
		return issues, core.Invalid("Markdown 不是有效的 UTF-8 文本。")
	}
	md := strings.ReplaceAll(string(raw), "\r\n", "\n")
	pics := map[string]picture{}
	seen := map[string]bool{}
	var rewritten strings.Builder
	cursor := 0
	for _, m := range imageRef.FindAllSubmatchIndex(maskCode(md), -1) {
		a, b := m[2], m[3]
		if a < 0 {
			a, b = m[4], m[5]
		}
		ref := strings.TrimSpace(md[a:b])
		if ref == "" || external.MatchString(ref) {
			continue
		}
		f := idx.match(it.Key, ref)
		if f.ID == "" {
			issues = append(issues, "图片未匹配："+ref)
			continue
		}
		if !seen[f.ID] {
			seen[f.ID] = true
			if len(pics) >= limit {
				issues = append(issues, "超出每篇图片数量限制："+ref)
				continue
			}
			data, e := assembled(r, f)
			if e != nil {
				issues = append(issues, "图片读回失败："+ref)
				continue
			}
			p, _, e := prepare(r, core.ID(), path.Base(f.Path), data)
			if e != nil {
				issues = append(issues, "图片上传失败："+ref)
				continue
			}
			pics[f.ID] = p
		}
		if p, ok := pics[f.ID]; ok {
			rewritten.WriteString(md[cursor:a])
			rewritten.WriteString(p.url())
			cursor = b
		}
	}
	rewritten.WriteString(md[cursor:])
	body := payload(it.Key, rewritten.String())
	batch := r.Param("batchId")
	// Create the review, its one private draft, the media records and the item
	// outcome atomically. Concurrent finalize requests cannot create extra drafts.
	e = core.Transaction(r, func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE batch_job_items SET processing_state='done',issues=?,state_version=state_version+1,updated_at=? WHERE id=? AND processing_state='pending'`, encoded(issues), core.Now(), it.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errTaken
		}
		now := core.Now()
		review, draft := core.ID(), core.ID()
		if _, err = tx.Exec(`INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES(?,'review',?,?,?)`, review, owner, review, now); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO reviews(id,plugin_id,source_kind) VALUES(?,NULL,'community')`, review); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO content_drafts(id,owner_id,draft_type,review_id,payload,payload_schema_version,save_version,created_at,saved_at) VALUES(?,?,'review',?,?,3,1,?,?)`, draft, owner, review, body, now, now); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO draft_save_receipts(draft_id,request_key,expected_version,payload_digest,result_version,saved_at) VALUES(?,?,0,?,1,?)`, draft, "review_import_save:"+batch+":"+it.ID, core.Digest(body), now); err != nil {
			return err
		}
		for fid, p := range pics {
			if _, err = tx.Exec(`INSERT INTO attachments(id,uploaded_by,original_filename,created_at) VALUES(?,?,?,?)`, p.id, owner, p.name, now); err != nil {
				return err
			}
			if err = p.save(tx, now); err != nil {
				return err
			}
			if _, err = tx.Exec(`INSERT INTO draft_attachment_links(draft_id,file_id,usage) VALUES(?,?,'body')`, draft, p.files[1].id); err != nil {
				return err
			}
			if _, err = tx.Exec(`INSERT INTO batch_item_input_links(batch_id,item_id,input_id,usage,created_at) VALUES(?,?,?,'referenced_image',?)`, batch, it.ID, fid, now); err != nil {
				return err
			}
		}
		_, err = tx.Exec(`UPDATE batch_job_items SET draft_id=? WHERE id=?`, draft, it.ID)
		return err
	})
	if e != nil {
		for _, p := range pics {
			p.discard(r.App.MediaDir)
		}
	}
	return issues, e
}
func finalize(r *core.Request) (any, error) {
	owner, _, err := own(r)
	if err != nil {
		return nil, err
	}
	files, items, err := loadBatch(r)
	if err != nil {
		return nil, err
	}
	limit, err := setting(r.DB, "media.max_images_per_review", 20)
	if err != nil {
		return nil, err
	}
	idx := index{map[string]inputFile{}, map[string]inputFile{}}
	sources := map[string]inputFile{}
	for _, f := range files {
		if f.State != "ready" {
			continue
		}
		if f.Kind == "markdown" {
			sources[f.Path] = f
			continue
		}
		key := strings.ToLower(f.Path)
		base := path.Base(key)
		if _, ok := idx.byPath[key]; ok {
			idx.byPath[key] = inputFile{}
		} else {
			idx.byPath[key] = f
		}
		if _, ok := idx.byName[base]; ok {
			idx.byName[base] = inputFile{}
		} else {
			idx.byName[base] = f
		}
	}
	created, failed, skipped := 0, 0, 0
	results := []M{}
	for _, it := range items {
		if it.State != "pending" {
			continue
		}
		f, ok := sources[it.Key]
		issues := []string{}
		if !ok {
			skipped++
			issues = append(issues, "正文文件还没传完，先跳过")
		} else {
			issues, err = importDraft(r, owner, it, f, idx, limit)
			if err == errTaken {
				continue
			}
			if err != nil {
				if r.R.Context().Err() != nil {
					return nil, r.R.Context().Err()
				}
				msg := "生成草稿失败"
				if err == errDigest || err == errMissing {
					msg = err.Error()
				} else if domain, ok := err.(*core.Error); ok {
					msg = domain.Message
				}
				issues = append(issues, msg)
				res, e := r.DB.Exec(`UPDATE batch_job_items SET processing_state='failed',issues=?,state_version=state_version+1,updated_at=? WHERE id=? AND processing_state='pending'`, encoded(issues), core.Now(), it.ID)
				if e != nil {
					return nil, e
				}
				if n, _ := res.RowsAffected(); n == 0 {
					continue
				}
				failed++
			} else {
				created++
			}
		}
		results = append(results, M{"itemKey": it.Key, "issues": issues})
	}
	summary := M{"created": created, "failed": failed, "skipped": skipped}
	batch := r.Param("batchId")
	err = core.Transaction(r, func(tx *sql.Tx) error {
		return record(tx, r, batch, "author.import.finalize", "author_import_finalize:"+batch+":"+core.ID(), "作者文件夹导入收尾：生成草稿并改写图片引用", M{"items": len(results)}, summary)
	})
	summary["issues"] = results
	return summary, err
}
