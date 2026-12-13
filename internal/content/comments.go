package content

import (
	"database/sql"
	"log/slog"
	"review/internal/core"
	"time"
	"unicode/utf8"
)

func listComments(r *request) (any, error) {
	p, e := pageOf(r)
	if e != nil {
		return nil, e
	}
	entity, root := r.Param("contentId"), r.Param("commentId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		if e := mustPublic(tx, entity); e != nil {
			return nil, e
		}
		from := ` FROM comments c JOIN comment_revisions v ON v.id=c.published_revision_id AND v.comment_id=c.id WHERE c.content_entity_id=? AND c.hidden_at IS NULL `
		args := []any{entity}
		if root == "" {
			from += ` AND c.root_comment_id IS NULL AND c.reply_to_comment_id IS NULL AND (c.deleted_at IS NULL OR EXISTS(SELECT 1 FROM comments x WHERE x.root_comment_id=c.id AND x.published_revision_id IS NOT NULL))`
		} else {
			var one int
			if e := tx.QueryRow(`SELECT 1 FROM comments WHERE id=? AND content_entity_id=? AND reply_to_comment_id IS NULL AND published_revision_id IS NOT NULL AND hidden_at IS NULL`, root, entity).Scan(&one); e != nil {
				return nil, missing(e)
			}
			from += ` AND c.root_comment_id=? AND c.deleted_at IS NULL`
			args = append(args, root)
		}
		var total int
		if e := tx.QueryRow(`SELECT count(*)`+from, args...).Scan(&total); e != nil {
			return nil, e
		}
		rows, e := tx.Query(`SELECT c.id,c.author_id,CASE WHEN c.deleted_at IS NULL THEN v.body ELSE '' END,c.reply_to_comment_id,c.root_comment_id,c.published_revision_id,c.latest_submitted_revision_id,c.created_at,c.first_published_at,c.edited_at,c.deleted_at,(SELECT count(*) FROM comments x WHERE x.root_comment_id=c.id AND x.published_revision_id IS NOT NULL AND x.deleted_at IS NULL AND x.hidden_at IS NULL)`+from+` ORDER BY c.first_published_at ASC,c.id ASC LIMIT ? OFFSET ?`, append(args, p.size, p.offset())...)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		items := []M{}
		for rows.Next() {
			var id, user, body, pub string
			var reply, thread, latest *string
			var created int64
			var first, edited, deleted *int64
			var count int
			if e = rows.Scan(&id, &user, &body, &reply, &thread, &pub, &latest, &created, &first, &edited, &deleted, &count); e != nil {
				return nil, e
			}
			items = append(items, M{"commentId": id, "contentEntityId": entity, "authorId": user, "body": body, "replyToCommentId": reply, "rootCommentId": thread, "publishedRevisionId": pub, "latestSubmittedRevisionId": latest, "createdAt": created, "firstPublishedAt": first, "editedAt": edited, "deletedAt": deleted, "hiddenAt": nil, "replyCount": count})
		}
		return p.build(items, total), rows.Err()
	})
}
func writeComment(r *request) (any, error) {
	b, e := bind(r)
	if e != nil {
		return nil, e
	}
	entity, id := r.Param("contentId"), r.Param("commentId")
	body, key := text(b["body"]), text(b["requestKey"])
	reply := optional(b["replyToCommentId"])
	edit := id != ""
	if blank(body) || utf8.RuneCountInString(body) > 20000 {
		return nil, field("body", "评论正文不能为空且不得超过 20000 个字符。")
	}
	if blank(key) {
		return nil, field("requestKey", "缺少请求标识。")
	}
	if edit {
		if e = checkID(id, "comment_id"); e != nil {
			return nil, e
		}
	} else if reply != nil {
		if e = checkID(text(reply), "reply_to_comment_id"); e != nil {
			return nil, e
		}
	}
	hash := digest(M{"contentEntityId": entity, "body": body, "replyToCommentId": reply})
	if edit {
		hash = digest(M{"operation": "edit_comment", "commentId": id, "body": body})
	}
	if e = core.Limit(r, "rate_limits.comment_changes_per_minute", 5, time.Minute); e != nil {
		return nil, e
	}
	created := false
	result, e := transact(r, 202, func(tx *sql.Tx) (M, error) {
		if e := mustPublic(tx, entity); e != nil {
			return nil, e
		}
		var root any
		if edit {
			var owner string
			var deleted bool
			var rootID, replyID *string
			err := tx.QueryRow(`SELECT author_id,deleted_at IS NOT NULL,root_comment_id,reply_to_comment_id FROM comments WHERE id=? AND content_entity_id=?`, id, entity).Scan(&owner, &deleted, &rootID, &replyID)
			if err != nil {
				return nil, missing(err)
			}
			if owner != r.UserID {
				return nil, core.Forbidden()
			}
			if deleted {
				return nil, core.Missing()
			}
			root, reply = rootID, replyID
		}
		if out, err := replay(tx, r.UserID, key, hash, false); err != nil || out != nil {
			return out, err
		}
		now, rev, sub := core.Now(), core.ID(), core.ID()
		if !edit {
			if reply != nil {
				var thread string
				err := tx.QueryRow(`SELECT COALESCE(root_comment_id,id) FROM comments WHERE id=? AND content_entity_id=?`, reply, entity).Scan(&thread)
				if err != nil {
					return nil, missing(err)
				}
				root = thread
			}
			id = core.ID()
			if _, err := tx.Exec(`INSERT INTO comments(id,content_entity_id,author_id,reply_to_comment_id,root_comment_id,created_at) VALUES(?,?,?,?,?,?)`, id, entity, r.UserID, reply, root, now); err != nil {
				return nil, err
			}
		}
		_, err := tx.Exec(`INSERT INTO comment_revisions(id,comment_id,revision_number,body,submitted_at) SELECT ?,?,COALESCE(MAX(revision_number),0)+1,?,? FROM comment_revisions WHERE comment_id=?`, rev, id, body, now, id)
		if err != nil {
			return nil, err
		}
		ctx := M{"contentEntityId": entity, "commentId": id, "rootCommentId": root, "replyToCommentId": reply}
		if edit {
			ctx["edit"] = true
		}
		_, err = tx.Exec(`INSERT INTO content_submissions(id,submitted_by,submission_type,comment_revision_id,request_key,request_digest,processing_state,state_version,publication_context,submitted_at,updated_at) VALUES(?,?,'comment_revision',?,?,?,'pending',0,?,?,?)`, sub, r.UserID, rev, key, hash, encode(ctx), now, now)
		if err != nil {
			return nil, err
		}
		if edit {
			if _, err = tx.Exec(`UPDATE comments SET latest_submitted_revision_id=? WHERE id=?`, rev, id); err != nil {
				return nil, err
			}
		}
		_, err = enqueue(tx, "comment_check", sub, r.UserID, "comment_check", M{"submissionId": sub, "commentId": id, "contentEntityId": entity}, now)
		if err != nil {
			return nil, err
		}
		created = true
		return M{"commentId": id, "revisionId": rev, "submissionId": sub, "created": true}, nil
	})
	if e != nil || !created {
		if err := core.Refund(r, "rate_limits.comment_changes_per_minute"); err != nil {
			slog.Warn("comment rate refund failed", "request_id", r.RequestID)
		}
	}
	return result, e
}
func deleteComment(r *request) (any, error) {
	id := r.Param("commentId")
	if e := checkID(id, "comment_id"); e != nil {
		return nil, e
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		var owner string
		var deleted, replies bool
		e := tx.QueryRow(`SELECT author_id,deleted_at IS NOT NULL,EXISTS(SELECT 1 FROM comments x WHERE (x.root_comment_id=c.id OR x.reply_to_comment_id=c.id) AND x.published_revision_id IS NOT NULL AND x.deleted_at IS NULL) FROM comments c WHERE c.id=? AND c.content_entity_id=?`, id, r.Param("contentId")).Scan(&owner, &deleted, &replies)
		if e != nil {
			return nil, missing(e)
		}
		if owner != r.UserID {
			return nil, core.Forbidden()
		}
		if !deleted {
			if _, e = tx.Exec(`UPDATE comments SET deleted_at=? WHERE id=? AND deleted_at IS NULL`, core.Now(), id); e != nil {
				return nil, e
			}
		}
		return M{"deleted": !deleted, "alreadyDeleted": deleted, "hasReplies": replies}, nil
	})
}
