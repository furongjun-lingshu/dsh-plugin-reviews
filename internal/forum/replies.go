package forum

import (
	"database/sql"

	"review/internal/core"
)

func listReplies(r *core.Request) (any, error) {
	id := r.Param("postId")
	post, err := readPost(r.DB, r, id)
	if err != nil {
		return nil, err
	}
	rows, err := queryMaps(r.DB, `SELECT f.id AS replyId,f.post_id AS postId,f.author_id AS authorId,u.nickname AS authorNickname,
 u.avatar_url AS authorAvatarUrl,f.parent_id AS parentId,f.body_md AS bodyMd,f.status,f.like_count AS likeCount,
 f.created_at AS createdAt,f.edited_at AS editedAt,l.user_id IS NOT NULL AS likedByMe
 FROM forum_post_replies f JOIN users u ON u.id=f.author_id
 LEFT JOIN forum_post_reply_likes l ON l.reply_id=f.id AND l.user_id=?
 WHERE f.post_id=? ORDER BY f.created_at,f.id`, r.UserID, id)
	if err != nil {
		return nil, err
	}
	tops := []M{}
	byID := map[string]M{}
	for _, row := range rows {
		if row["status"] == "deleted" && row["authorId"] != r.UserID && !post.moderate(r) {
			row["bodyMd"] = nil
		}
		row["children"] = []M{}
		row["likedByMe"] = row["likedByMe"] == int64(1)
		if row["parentId"] == nil {
			tops = append(tops, row)
			byID[row["replyId"].(string)] = row
		}
	}
	for _, row := range rows {
		if id, ok := row["parentId"].(string); ok {
			if parent := byID[id]; parent != nil {
				parent["children"] = append(parent["children"].([]M), row)
			}
		}
	}
	return M{"items": tops, "total": len(rows)}, nil
}

func createReply(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	text, id := str(body["bodyMd"]), r.Param("postId")
	parent, _ := body["parentId"].(string)
	if err := checkText(text, "正文", 10000, true); err != nil {
		return nil, err
	}
	ids, _, err := fileInput(body)
	if err != nil {
		return nil, err
	}
	oldFiles, _ := body["fileIds"].([]any)
	if parent != "" && (len(oldFiles) > 0 || len(ids) > 0) {
		return nil, core.Invalid("回复的回复不能带图片。")
	}
	return transact(r, 201, func(tx *sql.Tx) (M, error) {
		if err := consume(tx, r, "forum_reply"); err != nil {
			return nil, err
		}
		post, err := readPost(tx, r, id)
		if err != nil {
			return nil, err
		}
		if post.Status == "deleted" {
			return nil, core.Invalid("该帖已删除，不能回复。")
		}
		if reason := post.postingReason(r); reason != "" {
			return nil, core.Fail(403, "forbidden", reason)
		}
		recipient, kind := post.Author, "forum_reply"
		if parent != "" {
			var parentPost, status string
			var nested bool
			err := tx.QueryRow(`SELECT post_id,author_id,parent_id IS NOT NULL,status FROM forum_post_replies WHERE id=?`, parent).Scan(&parentPost, &recipient, &nested, &status)
			if err == sql.ErrNoRows {
				return nil, core.Invalid("要回复的那条不存在。")
			}
			if err != nil {
				return nil, err
			}
			if parentPost != id {
				return nil, core.Invalid("回复与帖子不匹配。")
			}
			if nested {
				return nil, core.Invalid("回复最多两层：不能回复「回复的回复」。")
			}
			if status == "deleted" {
				return nil, core.Invalid("那条回复已删除，不能回复。")
			}
			kind = "forum_reply_to_reply"
		}
		reply, now := core.ID(), core.Now()
		if _, err := tx.Exec(`INSERT INTO forum_post_replies(id,post_id,author_id,parent_id,body_md,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, reply, id, r.UserID, nullable(parent), text, now, now); err != nil {
			return nil, err
		}
		if err := attach(tx, replyLink, reply, r.UserID, ids, now); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`UPDATE forum_posts SET reply_count=reply_count+1,last_reply_at=?,updated_at=? WHERE id=?`, now, now, id); err != nil {
			return nil, err
		}
		detail := excerpt(text, 80)
		if detail == "" {
			detail = "回复了你。"
		}
		return M{"replyId": reply}, notify(tx, r.UserID, recipient, kind, "forum_reply:"+reply, detail, now)
	})
}

func deleteReply(r *core.Request) (any, error) {
	id := r.Param("replyId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		var postID, author, status string
		err := tx.QueryRow(`SELECT post_id,author_id,status FROM forum_post_replies WHERE id=?`, id).Scan(&postID, &author, &status)
		if err != nil {
			return nil, missing(err)
		}
		p, err := readPost(tx, r, postID)
		if err != nil {
			return nil, err
		}
		if author != r.UserID && !p.moderate(r) {
			return nil, core.Forbidden()
		}
		if status == "deleted" {
			return M{"deleted": true}, nil
		}
		now := core.Now()
		if _, err = tx.Exec(`UPDATE forum_post_replies SET status='deleted',deleted_by=?,deleted_at=?,updated_at=? WHERE id=?`, r.UserID, now, now, id); err != nil {
			return nil, err
		}
		_, err = tx.Exec(`UPDATE forum_posts SET reply_count=MAX(reply_count-1,0),updated_at=? WHERE id=?`, now, postID)
		return M{"deleted": true}, err
	})
}

func toggleLike(r *core.Request) (any, error) {
	// Only the route selects the target table; all user values are parameters.
	id, table, likes, key := r.Param("postId"), "forum_posts", "forum_post_likes", "post_id"
	if reply := r.Param("replyId"); reply != "" {
		id, table, likes, key = reply, "forum_post_replies", "forum_post_reply_likes", "reply_id"
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		var status string
		var child bool
		var err error
		if key == "post_id" {
			err = tx.QueryRow(`SELECT status FROM forum_posts WHERE id=?`, id).Scan(&status)
		} else {
			err = tx.QueryRow(`SELECT status,parent_id IS NOT NULL FROM forum_post_replies WHERE id=?`, id).Scan(&status, &child)
		}
		if err != nil {
			return nil, missing(err)
		}
		if status == "deleted" {
			return nil, core.Invalid("不能给已删除的内容点赞。")
		}
		if child {
			return nil, core.Invalid("只有顶层回复可以点赞。")
		}
		removed, err := tx.Exec(`DELETE FROM `+likes+` WHERE `+key+`=? AND user_id=?`, id, r.UserID)
		if err != nil {
			return nil, err
		}
		n, err := removed.RowsAffected()
		if err != nil {
			return nil, err
		}
		delta := -1
		if n == 0 {
			if _, err = tx.Exec(`INSERT INTO `+likes+`(`+key+`,user_id,created_at) VALUES(?,?,?)`, id, r.UserID, core.Now()); err != nil {
				return nil, err
			}
			delta = 1
		}
		var count int
		err = tx.QueryRow(`UPDATE `+table+` SET like_count=MAX(like_count+?,0) WHERE id=? RETURNING like_count`, delta, id).Scan(&count)
		return M{"liked": n == 0, "count": count}, err
	})
}
