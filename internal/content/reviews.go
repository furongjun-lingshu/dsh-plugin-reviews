package content

import (
	"database/sql"
	"encoding/json"
	"review/internal/core"
)

func enqueue(tx *sql.Tx, typ, submission string, user any, group string, data M, now int64) (string, error) {
	key := typ + ":" + submission
	id := core.ID()
	res, e := tx.Exec(`INSERT INTO background_tasks(id,task_type,deduplication_key,requested_by,payload,scheduling_group,processing_state,available_at,created_at,updated_at) VALUES(?,?,?,?,?,?,'queued',?,?,?) ON CONFLICT(task_type,deduplication_key) DO NOTHING`, id, typ, key, user, encode(data), group, now, now, now)
	if e != nil {
		return "", e
	}
	n, e := res.RowsAffected()
	if e == nil && n == 0 {
		e = tx.QueryRow(`SELECT id FROM background_tasks WHERE task_type=? AND deduplication_key=?`, typ, key).Scan(&id)
	}
	return id, e
}

// Submission keys are shared by review submissions, new comments and edits.
func replay(tx *sql.Tx, user, key, hash string, review bool) (M, error) {
	var id, old string
	var rid, rev, cid, crev *string
	err := tx.QueryRow(`SELECT s.id,s.request_digest,r.review_id,s.review_revision_id,c.comment_id,s.comment_revision_id FROM content_submissions s LEFT JOIN review_revisions r ON r.id=s.review_revision_id LEFT JOIN comment_revisions c ON c.id=s.comment_revision_id WHERE s.submitted_by=? AND s.request_key=?`, user, key).Scan(&id, &old, &rid, &rev, &cid, &crev)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if old != hash || review != (rev != nil) {
		return nil, reused()
	}
	if review {
		return M{"submissionId": id, "reviewId": rid, "reviewRevisionId": rev, "processingState": "pending", "taskId": nil}, nil
	}
	return M{"submissionId": id, "commentId": cid, "revisionId": crev, "created": false}, nil
}
func submitDraft(r *request) (any, error) {
	b, e := bind(r)
	if e != nil {
		return nil, e
	}
	id, key := text(b["draftId"]), text(b["requestKey"])
	if blank(id) || blank(key) {
		return nil, core.Invalid("缺少草稿标识或请求标识。")
	}
	ver, ok := integer(b["expectedSaveVersion"])
	if !ok {
		return nil, field("expectedSaveVersion", "缺少作者确认的保存版本。")
	}
	refs, e := assessment(b, true)
	if e != nil {
		return nil, e
	}
	title, body := text(b["title"]), text(b["bodyMarkdown"])
	images := bodyImages(body)
	hash := digest(M{"draftId": id, "expectedSaveVersion": ver, "title": title, "bodyMarkdown": body, "verdict": b["verdict"], "evidenceRefs": refs, "assessmentLevel": b["assessmentLevel"]})
	return transact(r, 202, func(tx *sql.Tx) (M, error) {
		if out, e := replay(tx, r.UserID, key, hash, true); e != nil || out != nil {
			return out, e
		}
		d, e := owned(tx, id, r.UserID)
		if e != nil {
			return nil, e
		}
		if d.ver != ver {
			return nil, stale("草稿已被其他窗口修改，请读取当前内容后重新确认。", M{"current_save_version": d.ver, "expected_save_version": ver})
		}
		if d.plugin == nil {
			return nil, field("plugin_id", "评测尚未选择插件，无法提交。")
		}
		if blank(title) {
			return nil, field("title", "请填写评测标题。")
		}
		rev, sub, now := core.ID(), core.ID(), core.Now()
		var evidence any
		if len(refs) > 0 {
			evidence = encode(refs)
		}
		_, e = tx.Exec(`INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,verdict,evidence_refs,assessment_level,submitted_at) SELECT ?,?,COALESCE(MAX(revision_number),0)+1,?,?,?,?,?,?,?,?,? FROM review_revisions WHERE review_id=?`, rev, d.review, d.plugin, title, body, encode(version(b["pluginVersion"])), encode(version(b["dshVersion"])), b["verdict"], evidence, b["assessmentLevel"], now, d.review)
		if e != nil {
			return nil, e
		}
		if e = snapshotImages(tx, id, rev, r.UserID, images); e != nil {
			return nil, e
		}
		_, e = tx.Exec(`INSERT INTO content_submissions(id,submitted_by,submission_type,review_revision_id,draft_id,draft_save_version,request_key,request_digest,processing_state,state_version,publication_context,submitted_at,updated_at) VALUES(?,?,'review_revision',?,?,?,?,?,'pending',0,'{"publish_intent":"publish","expected_public_revision":null}',?,?)`, sub, r.UserID, rev, id, ver, key, hash, now, now)
		if e != nil {
			return nil, e
		}
		if _, e = tx.Exec(`UPDATE reviews SET latest_submitted_revision_id=? WHERE id=?`, rev, d.review); e != nil {
			return nil, e
		}
		if _, e = tx.Exec(`UPDATE content_drafts SET deleted_at=? WHERE id=?`, now, id); e != nil {
			return nil, e
		}
		task, e := enqueue(tx, "review_check", sub, r.UserID, "author:"+r.UserID, M{"submission_id": sub}, now)
		return M{"submissionId": sub, "reviewRevisionId": rev, "reviewId": d.review, "processingState": "pending", "taskId": task}, e
	})
}

const visibleReviews = ` FROM reviews r JOIN content_entities ce ON ce.id=r.id JOIN review_revisions v ON v.id=r.published_revision_id AND v.review_id=r.id WHERE ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL `

func listReviews(r *request) (any, error) {
	p, e := pageOf(r)
	if e != nil {
		return nil, e
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		var total int
		if e := tx.QueryRow(`SELECT count(*)` + visibleReviews).Scan(&total); e != nil {
			return nil, e
		}
		rows, e := tx.Query(`SELECT r.id,r.plugin_id,r.source_kind,v.title,v.id,v.revision_number,ce.public_updated_at`+visibleReviews+` ORDER BY ce.public_updated_at DESC,r.id ASC LIMIT ? OFFSET ?`, p.size, p.offset())
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		items := []M{}
		for rows.Next() {
			var id, source, title, rev string
			var plugin *string
			var num int
			var at *int64
			if e = rows.Scan(&id, &plugin, &source, &title, &rev, &num, &at); e != nil {
				return nil, e
			}
			items = append(items, M{"reviewId": id, "pluginId": plugin, "sourceKind": source, "title": title, "revisionId": rev, "revisionNumber": num, "publishedAt": iso(at)})
		}
		return p.build(items, total), rows.Err()
	})
}
func getReview(r *request) (any, error) {
	id := r.Param("reviewId")
	var source, title, body, rev, pv, dv, author string
	var plugin, verdict, refs *string
	var first, updated *int64
	var number int
	e := r.DB.QueryRow(`SELECT r.plugin_id,r.source_kind,v.title,v.body_markdown,v.id,v.revision_number,v.plugin_version,v.dsh_version,v.verdict,v.evidence_refs,(SELECT nickname FROM users WHERE id=ce.author_id),ce.first_published_at,ce.public_updated_at`+visibleReviews+` AND r.id=?`, id).Scan(&plugin, &source, &title, &body, &rev, &number, &pv, &dv, &verdict, &refs, &author, &first, &updated)
	if e != nil {
		return nil, missing(e)
	}
	var evidence any
	if refs != nil {
		evidence = json.RawMessage(*refs)
	}
	return M{"reviewId": id, "pluginId": plugin, "sourceKind": source, "title": title, "bodyMarkdown": body, "revisionId": rev, "revisionNumber": number, "pluginVersion": json.RawMessage(pv), "dshVersion": json.RawMessage(dv), "verdict": verdict, "evidenceRefs": evidence, "authorNickname": author, "firstPublishedAt": iso(first), "publicUpdatedAt": iso(updated)}, nil
}
func revisions(r *request) (any, error) {
	id := r.Param("reviewId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		var author string
		var pub *string
		var hidden, withdrawn bool
		e := tx.QueryRow(`SELECT ce.author_id,r.published_revision_id,ce.hidden_at IS NOT NULL,ce.withdrawn_at IS NOT NULL FROM reviews r JOIN content_entities ce ON ce.id=r.id WHERE r.id=?`, id).Scan(&author, &pub, &hidden, &withdrawn)
		if e != nil {
			return nil, missing(e)
		}
		privileged := r.UserID == author || r.Role == "admin"
		visible := pub != nil && !hidden && !withdrawn
		if !privileged && !visible {
			return nil, core.Missing()
		}
		rows, e := tx.Query(`SELECT v.id,v.revision_number,v.submitted_at,v.title,v.body_markdown,s.processing_state IS 'published' FROM review_revisions v LEFT JOIN content_submissions s ON s.review_revision_id=v.id WHERE v.review_id=? ORDER BY v.revision_number DESC,v.id DESC`, id)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		items := []M{}
		for rows.Next() {
			var rev, title, body string
			var n int
			var at int64
			var was bool
			if e = rows.Scan(&rev, &n, &at, &title, &body, &was); e != nil {
				return nil, e
			}
			current := pub != nil && *pub == rev
			was = was || current
			if !privileged && !was {
				continue
			}
			status := "unpublished"
			if current {
				status = "current"
			} else if was {
				status = "superseded"
			}
			item := M{"revisionId": rev, "revisionNumber": n, "submittedAt": iso(&at), "status": status, "isCurrentPublished": current, "wasPublished": was, "isSuperseded": was && !current, "isWithdrawn": withdrawn, "publiclyAvailable": current && visible}
			if privileged {
				item["title"] = title
				item["bodyMarkdown"] = body
				item["bodyHtml"] = core.Markdown(body)
			}
			items = append(items, item)
		}
		return M{"reviewId": id, "currentPublishedRevisionId": pub, "canReadBodies": privileged, "publiclyVisible": visible, "withdrawn": withdrawn, "hidden": hidden, "total": len(items), "revisions": items}, rows.Err()
	})
}
func helpful(r *request) (any, error) {
	id := r.Param("reviewId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		if r.R.Method == "POST" {
			var one int
			if e := tx.QueryRow(`SELECT 1`+visibleReviews+` AND r.id=?`, id).Scan(&one); e != nil {
				return nil, missing(e)
			}
			res, e := tx.Exec(`DELETE FROM review_helpful_votes WHERE user_id=? AND review_id=?`, r.UserID, id)
			if e != nil {
				return nil, e
			}
			n, e := res.RowsAffected()
			if e != nil {
				return nil, e
			}
			if n == 0 {
				if _, e = tx.Exec(`INSERT INTO review_helpful_votes(user_id,review_id,created_at) VALUES(?,?,?)`, r.UserID, id, core.Now()); e != nil {
					return nil, e
				}
			}
		}
		var count int
		var voted bool
		e := tx.QueryRow(`SELECT count(*),count(*) FILTER(WHERE user_id=?)>0 FROM review_helpful_votes WHERE review_id=?`, r.UserID, id).Scan(&count, &voted)
		return M{"count": count, "helpful": voted}, e
	})
}
