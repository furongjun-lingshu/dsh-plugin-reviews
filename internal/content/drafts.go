package content

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"review/internal/core"
	"strings"
)

func version(v any) any {
	if v == nil {
		return M{"kind": "unknown"}
	}
	return v
}
func normalizeVersion(raw any, path string) (M, error) {
	obj, _ := version(raw).(M)
	v := M{"kind": obj["kind"]}
	opt := "reason"
	switch obj["kind"] {
	case "unknown":
	case "known":
		if blank(obj["value"]) {
			return nil, field(path+".value", "已知版本必须填写版本值。")
		}
		v["value"] = obj["value"]
		opt = "source"
	default:
		return nil, field(path+".kind", "版本 kind 必须是 known 或 unknown。")
	}
	if x, exists := obj[opt]; exists {
		if _, ok := x.(string); !ok {
			return nil, field(path+"."+opt, "版本线索必须是文本。")
		}
		v[opt] = x
	}
	return v, nil
}
func assessment(b M, publish bool) ([]M, error) {
	vp, ep, ap := "payload.verdict", "payload.evidence", "payload.assessmentLevel"
	if publish {
		vp, ep, ap = "verdict", "evidenceRefs", "assessmentLevel"
	}
	required := false
	switch b["verdict"] {
	case nil:
		if publish {
			return nil, field(vp, "评测必须给出一个判定（五状态之一）。")
		}
	case "undetermined", "untestable":
	case "helpful", "harmful", "no-difference":
		required = publish
	default:
		return nil, field(vp, "判定不在五状态之内。")
	}
	refs, ok := b["evidenceRefs"].([]any)
	if !ok && b["evidenceRefs"] != nil {
		return nil, field(ep, "证据链必须是数组。")
	}
	if len(refs) > 10 {
		return nil, field(ep, "证据最多 10 条。")
	}
	if required && len(refs) == 0 {
		return nil, field(ep, "有结论的判定必须带证据链（至少一条可复核链接）。")
	}
	out := make([]M, 0, len(refs))
	for i, ref := range refs {
		path := fmt.Sprintf("%s[%d]", ep, i)
		o, _ := ref.(M)
		url := trim(text(o["url"]))
		low := strings.ToLower(url)
		if units(url) > 500 || strings.IndexFunc(url, whitespace) >= 0 || !(strings.HasPrefix(low, "https://") || strings.HasPrefix(low, "http://")) {
			return nil, field(path+".url", "证据链接必须是可点开的 http(s) 地址。")
		}
		var note any
		if o["note"] != nil {
			n, ok := o["note"].(string)
			n = trim(n)
			if !ok || units(n) > 200 {
				return nil, field(path+".note", "证据备注必须是最多 200 字的文本或 null。")
			}
			if n != "" {
				note = n
			}
		}
		out = append(out, M{"url": url, "note": note})
	}
	switch b["assessmentLevel"] {
	case nil:
		if publish {
			return nil, field(ap, "提交前请选择测评档位（快测／标准测评／深度审计／仅安全审计）。")
		}
	case "quick", "standard", "security", "deep":
	default:
		return nil, field(ap, "测评档位不在四档之内。")
	}
	return out, nil
}
func payload(b M) (M, error) {
	p := M{"title": text(b["title"]), "pluginId": optional(b["pluginId"]), "verdict": b["verdict"], "assessmentLevel": b["assessmentLevel"]}
	if p["pluginId"] != nil {
		if err := checkID(text(p["pluginId"]), "payload.pluginId"); err != nil {
			return nil, err
		}
	}
	raw, _ := b["body"].([]any)
	body := make([]M, 0, len(raw))
	for i, item := range raw {
		seg, _ := item.(M)
		if blank(seg["key"]) {
			return nil, field(fmt.Sprintf("payload.body[%d].key", i), "正文分段标识必填。")
		}
		if _, ok := seg["markdown"].(string); !ok {
			return nil, field(fmt.Sprintf("payload.body[%d].markdown", i), "正文分段内容必须是文本。")
		}
		body = append(body, M{"key": seg["key"], "markdown": seg["markdown"]})
	}
	p["body"] = body
	refs, err := assessment(b, false)
	if err != nil {
		return nil, err
	}
	p["evidence"] = refs
	for _, key := range []string{"pluginVersion", "dshVersion"} {
		v, err := normalizeVersion(b[key], "payload."+key)
		if err != nil {
			return nil, err
		}
		p[key] = v
	}
	return p, nil
}

func pluginLabel(tx *sql.Tx, id any) (string, error) {
	var label string
	err := tx.QueryRow(`SELECT COALESCE(p.display_name,r.full_name)||CASE WHEN p.plugin_path IN ('','.') THEN '' ELSE ' / '||p.plugin_path END FROM plugins p JOIN repositories r ON r.id=p.repository_id WHERE p.id=?`, id).Scan(&label)
	if err == sql.ErrNoRows {
		return "", field("plugin_id", "所选插件不存在。")
	}
	return label, err
}
func insertDraft(tx *sql.Tx, user, review string, p M, now int64) (string, error) {
	id := core.ID()
	_, err := tx.Exec(`INSERT INTO content_drafts(id,owner_id,draft_type,review_id,payload,payload_schema_version,save_version,created_at,saved_at) VALUES(?,?,'review',?,?,3,0,?,?)`, id, user, review, encode(p), now, now)
	return id, err
}
func createDraft(r *request) (any, error) {
	b, e := bind(r)
	if e != nil {
		return nil, e
	}
	if blank(b["requestKey"]) {
		return nil, field("requestKey", "requestKey 必填。")
	}
	plugin := optional(b["pluginId"])
	if plugin != nil {
		if e = checkID(text(plugin), "plugin_id"); e != nil {
			return nil, e
		}
	}
	return transact(r, 201, func(tx *sql.Tx) (M, error) {
		if plugin != nil {
			if _, err := pluginLabel(tx, plugin); err != nil {
				return nil, err
			}
		}
		var id, review string
		var ver int64
		err := sql.ErrNoRows
		if b["fresh"] != true {
			err = tx.QueryRow(`SELECT d.id,d.review_id,d.save_version FROM content_drafts d JOIN reviews r ON r.id=d.review_id WHERE d.owner_id=? AND d.draft_type='review' AND d.deleted_at IS NULL AND r.plugin_id IS ? ORDER BY d.saved_at DESC,d.id DESC LIMIT 1`, r.UserID, plugin).Scan(&id, &review, &ver)
		}
		if err == sql.ErrNoRows {
			review = core.ID()
			now := core.Now()
			if _, err = tx.Exec(`INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES(?,'review',?,?,?)`, review, r.UserID, review, now); err != nil {
				return nil, err
			}
			if _, err = tx.Exec(`INSERT INTO reviews(id,plugin_id,source_kind) VALUES(?,?,'community')`, review, plugin); err != nil {
				return nil, err
			}
			p, e := payload(M{"pluginId": plugin})
			if e != nil {
				return nil, e
			}
			id, err = insertDraft(tx, r.UserID, review, p, now)
		}
		return M{"draftId": id, "reviewId": review, "saveVersion": ver}, err
	})
}

type draft struct {
	review, owner, raw          string
	plugin                      *string
	schema, ver, created, saved int64
}

func owned(tx *sql.Tx, id, user string) (draft, error) {
	var d draft
	if e := checkID(id, "draft_id"); e != nil {
		return d, e
	}
	e := tx.QueryRow(`SELECT d.review_id,d.owner_id,d.payload,r.plugin_id,d.payload_schema_version,d.save_version,d.created_at,d.saved_at FROM content_drafts d JOIN reviews r ON r.id=d.review_id WHERE d.id=? AND d.draft_type='review' AND d.deleted_at IS NULL`, id).Scan(&d.review, &d.owner, &d.raw, &d.plugin, &d.schema, &d.ver, &d.created, &d.saved)
	if e != nil {
		return d, missing(e)
	}
	if d.owner != user {
		return d, core.Forbidden()
	}
	return d, nil
}
func getDraft(r *request) (any, error) {
	id := r.Query("draftId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		d, e := owned(tx, id, r.UserID)
		if e != nil {
			return nil, e
		}
		var label any
		if d.plugin != nil {
			label, e = pluginLabel(tx, *d.plugin)
			if e != nil {
				return nil, e
			}
		}
		return M{"draftId": id, "reviewId": d.review, "ownerId": d.owner, "pluginId": d.plugin, "pluginLabel": label, "payload": json.RawMessage(d.raw), "payloadSchemaVersion": d.schema, "saveVersion": d.ver, "createdAt": d.created, "savedAt": d.saved}, nil
	})
}
func bindPlugin(r *request) (any, error) {
	b, e := bind(r)
	if e != nil {
		return nil, e
	}
	id, plugin := text(b["draftId"]), text(b["pluginId"])
	if e = checkID(plugin, "plugin_id"); e != nil {
		return nil, e
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		d, e := owned(tx, id, r.UserID)
		if e != nil {
			return nil, e
		}
		label, e := pluginLabel(tx, plugin)
		if e != nil {
			return nil, e
		}
		_, e = tx.Exec(`UPDATE reviews SET plugin_id=? WHERE id=?`, plugin, d.review)
		return M{"draftId": id, "pluginId": plugin, "pluginLabel": label}, e
	})
}
func saveDraft(r *request) (any, error) {
	b, e := bind(r)
	if e != nil {
		return nil, e
	}
	id, key := text(b["draftId"]), text(b["requestKey"])
	if blank(key) {
		return nil, field("requestKey", "请求标识不能为空。")
	}
	ver, ok := integer(b["expectedVersion"])
	if !ok {
		return nil, field("expectedVersion", "预期版本必须是非负整数。")
	}
	p, e := payload(b)
	if e != nil {
		return nil, e
	}
	raw := encode(p)
	hash := core.Digest(raw)
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		if e := checkID(id, "draft_id"); e != nil {
			return nil, e
		}
		// A receipt remains replayable after submission. Never return another author's receipt.
		var old, author string
		var saved, result int64
		err := tx.QueryRow(`SELECT d.owner_id,s.payload_digest,s.result_version,s.saved_at FROM draft_save_receipts s JOIN content_drafts d ON d.id=s.draft_id WHERE s.draft_id=? AND s.request_key=?`, id, key).Scan(&author, &old, &result, &saved)
		if err == nil {
			if author != r.UserID {
				return nil, core.Forbidden()
			}
			if old != hash {
				return nil, reused()
			}
			return M{"saveVersion": result, "savedAt": saved, "replayed": true}, nil
		}
		if err != sql.ErrNoRows {
			return nil, err
		}
		d, err := owned(tx, id, r.UserID)
		if err != nil {
			return nil, err
		}
		saved = core.Now()
		res, err := tx.Exec(`UPDATE content_drafts SET payload=?,save_version=save_version+1,saved_at=? WHERE id=? AND save_version=? AND deleted_at IS NULL`, raw, saved, id, ver)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if n != 1 {
			return nil, stale("草稿已被其他保存更新，请基于最新版本重试。", M{"current_version": d.ver, "expected_version": ver})
		}
		_, err = tx.Exec(`INSERT INTO draft_save_receipts(draft_id,request_key,expected_version,payload_digest,result_version,saved_at) VALUES(?,?,?,?,?,?)`, id, key, ver, hash, ver+1, saved)
		return M{"saveVersion": ver + 1, "savedAt": saved, "replayed": false}, err
	})
}
func deleteDrafts(r *request) (any, error) {
	batch := r.R.Method == "POST"
	ids := []any{r.Query("draftId")}
	if batch {
		b, e := bind(r)
		if e != nil {
			return nil, e
		}
		ids, _ = b["draftIds"].([]any)
		if len(ids) < 1 || len(ids) > 50 {
			return nil, field("draftIds", "一次请选择 1 至 50 份草稿。")
		}
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		seen := map[string]bool{}
		for _, v := range ids {
			id := text(v)
			if seen[id] {
				continue
			}
			seen[id] = true
			if e := removeDraft(tx, id, r.UserID); e != nil {
				return nil, e
			}
		}
		if batch {
			return M{"deleted": len(seen), "withdrawn": 0}, nil
		}
		return M{"deleted": true, "withdrawn": false}, nil
	})
}
func removeDraft(tx *sql.Tx, id, user string) error {
	d, e := owned(tx, id, user)
	if e != nil {
		return e
	}
	var submitted bool
	if e = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM content_submissions WHERE draft_id=?)`, id).Scan(&submitted); e != nil {
		return e
	}
	for _, q := range []string{`DELETE FROM draft_save_receipts WHERE draft_id=?`, `DELETE FROM draft_attachment_links WHERE draft_id=?`} {
		if _, e = tx.Exec(q, id); e != nil {
			return e
		}
	}
	mode := "hard"
	if submitted {
		mode = "soft"
	}
	now := core.Now()
	if e = audit(tx, "draft.delete", "draft_delete:"+id, "user", user, "draft", id, M{"review_id": d.review, "submitted": submitted}, M{"mode": mode}, "作者删除草稿", nil, now); e != nil {
		return e
	}
	if submitted {
		_, e = tx.Exec(`UPDATE content_drafts SET deleted_at=? WHERE id=?`, now, id)
		return e
	}
	if _, e = tx.Exec(`DELETE FROM content_drafts WHERE id=?`, id); e != nil {
		return e
	}
	res, e := tx.Exec(`DELETE FROM reviews WHERE id=? AND NOT EXISTS (SELECT 1 FROM review_revisions WHERE review_id=?)`, d.review, d.review)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil || n == 0 {
		return e
	}
	_, e = tx.Exec(`DELETE FROM content_entities WHERE id=?`, d.review)
	return e
}

var splitBody = regexp.MustCompile(`\n{2,}`)

func editDraft(r *request) (any, error) {
	review := r.Param("reviewId")
	if e := checkID(review, "review_id"); e != nil {
		return nil, e
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		var owner, id string
		var rev, plugin *string
		e := tx.QueryRow(`SELECT ce.author_id,COALESCE(r.published_revision_id,r.latest_submitted_revision_id),r.plugin_id FROM reviews r JOIN content_entities ce ON ce.id=r.id WHERE r.id=?`, review).Scan(&owner, &rev, &plugin)
		if e != nil {
			return nil, missing(e)
		}
		if owner != r.UserID {
			return nil, core.Forbidden()
		}
		e = tx.QueryRow(`SELECT id FROM content_drafts WHERE review_id=? AND owner_id=? AND draft_type='review' AND deleted_at IS NULL`, review, owner).Scan(&id)
		if e == nil {
			return M{"draftId": id}, nil
		}
		if e != sql.ErrNoRows {
			return nil, e
		}
		var title, body, pv, dv, refs string
		var verdict, level *string
		e = tx.QueryRow(`SELECT title,body_markdown,plugin_version,dsh_version,COALESCE(evidence_refs,'[]'),verdict,assessment_level FROM review_revisions WHERE id=? AND review_id=?`, rev, review).Scan(&title, &body, &pv, &dv, &refs, &verdict, &level)
		if e == sql.ErrNoRows {
			return nil, core.Conflict("这篇评测还没有可修改的修订。")
		}
		if e != nil {
			return nil, e
		}
		segments := []M{}
		for i, s := range splitBody.Split(body, -1) {
			segments = append(segments, M{"key": fmt.Sprintf("p%d", i), "markdown": s})
		}
		p := M{"title": title, "body": segments, "pluginId": plugin, "pluginVersion": json.RawMessage(pv), "dshVersion": json.RawMessage(dv), "verdict": verdict, "evidence": json.RawMessage(refs), "assessmentLevel": level}
		id, e = insertDraft(tx, owner, review, p, core.Now())
		return M{"draftId": id}, e
	})
}
