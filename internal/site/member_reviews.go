package site

import (
	"review/internal/core"
	"strings"
)

func memberReviews(r *core.Request) (any, error) {
	tab := r.Query("tab")
	if tab != "published" && tab != "submissions" {
		tab = "drafts"
	}
	q := memberSearch(r)
	like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
	var drafts, subs, pubs, limit int
	err := r.DB.QueryRow(`SELECT
 (SELECT count(*) FROM content_drafts WHERE owner_id=?1 AND draft_type='review' AND deleted_at IS NULL),
 (SELECT count(*) FROM content_submissions WHERE submitted_by=?1),
 (SELECT count(*) FROM reviews r JOIN content_entities ce ON ce.id=r.id WHERE ce.author_id=?1 AND r.published_revision_id IS NOT NULL AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL),
 min(2097152,max(16384,coalesce((SELECT cast(json_extract(value,'$') AS INTEGER) FROM site_settings WHERE key='imports.max_markdown_bytes'),524288)))`, r.UserID).Scan(&drafts, &subs, &pubs, &limit)
	if err != nil {
		return nil, err
	}
	sql := `SELECT d.id,coalesce(json_extract(d.payload,'$.title'),''),d.saved_at,d.save_version,r.published_revision_id IS NOT NULL,ce.withdrawn_at IS NOT NULL
 FROM content_drafts d LEFT JOIN reviews r ON r.id=d.review_id LEFT JOIN content_entities ce ON ce.id=d.review_id
 WHERE d.owner_id=? AND d.draft_type='review' AND d.deleted_at IS NULL AND coalesce(json_extract(d.payload,'$.title'),'') LIKE ? ESCAPE '\'
 ORDER BY d.saved_at DESC,d.id DESC`
	switch tab {
	case "submissions":
		sql = `SELECT s.id,coalesce(rev.title,''),s.submitted_at,s.submission_type,s.processing_state,coalesce(rev.review_id,''),r.published_revision_id IS NOT NULL,ce.withdrawn_at IS NOT NULL
 FROM content_submissions s LEFT JOIN review_revisions rev ON rev.id=s.review_revision_id LEFT JOIN reviews r ON r.id=rev.review_id LEFT JOIN content_entities ce ON ce.id=rev.review_id
 WHERE s.submitted_by=? AND coalesce(rev.title,'') LIKE ? ESCAPE '\' ORDER BY s.submitted_at DESC,s.id DESC`
	case "published":
		sql = `SELECT r.id,rev.title,coalesce(ce.public_updated_at,0) FROM reviews r JOIN content_entities ce ON ce.id=r.id JOIN review_revisions rev ON rev.id=r.published_revision_id
 WHERE ce.author_id=? AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL AND rev.title LIKE ? ESCAPE '\' ORDER BY ce.public_updated_at DESC,r.id DESC`
	}
	rows, err := r.DB.Query(sql, r.UserID, like)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	labels := map[string]string{"pending": "已提交，等待处理", "checking": "正在检查", "needs_changes": "需要修改或补充", "manual_review": "等待人工处理", "approved": "检查通过，等待发布", "published": "已发布", "ineligible": "已失去发布资格"}
	entries := []core.M{}
	for rows.Next() {
		var id, title, kind, state, review string
		var at, ver int64
		var public, withdrawn bool
		args := []any{&id, &title, &at}
		switch tab {
		case "drafts":
			args = append(args, &ver, &public, &withdrawn)
		case "submissions":
			args = append(args, &kind, &state, &review, &public, &withdrawn)
		}
		if err := rows.Scan(args...); err != nil {
			return nil, err
		}
		entries = append(entries, core.M{"id": id, "title": title, "at": at, "version": ver, "published": public, "withdrawn": withdrawn, "kind": kind, "state": labels[state], "review": review})
	}
	return core.M{"drafts": drafts, "submissions": subs, "published": pubs, "entries": entries, "tab": tab, "q": q, "limit": limit}, rows.Err()
}
