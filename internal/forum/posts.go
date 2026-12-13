package forum

import (
	"database/sql"
	"review/internal/core"
	"strconv"
)

const postColumns = `p.id AS postId,p.board_id AS boardId,b.slug AS boardSlug,b.name AS boardName,
 p.author_id AS authorId,u.nickname AS authorNickname,u.avatar_url AS authorAvatarUrl,p.title,p.body_md AS bodyMd,
 p.status,p.is_pinned AS isPinned,p.like_count AS likeCount,p.reply_count AS replyCount,p.created_at AS createdAt`
const postJoins = ` FROM forum_posts p JOIN users u ON u.id=p.author_id JOIN forum_boards b ON b.id=p.board_id`

func listPosts(r *core.Request) (any, error) {
	if err := ensureBoards(r); err != nil {
		return nil, err
	}
	slug := r.Param("slug")
	if slug == "" {
		slug = r.Query("boardSlug")
	}
	if slug == "" {
		slug = r.Query("slug")
	}
	b, err := readBoard(r.DB, r, "", slug)
	if err != nil {
		return nil, err
	}
	size := 20
	raw := r.Query("pageSize")
	if raw == "" {
		raw = r.Query("page_size")
	}
	if n, err := strconv.Atoi(raw); err == nil {
		size = min(40, max(1, n))
	}
	order := "p.is_pinned DESC,p.created_at DESC,p.id DESC"
	if r.Query("sort") == "last_reply" {
		order = "p.is_pinned DESC,COALESCE(p.last_reply_at,p.created_at) DESC,p.id DESC"
	}
	return postPage(r, size, `p.board_id=? AND p.status='published' AND p.review_state='published'`, order, b.ID)
}
func listMine(r *core.Request) (any, error) {
	status := "published"
	if r.Query("status") == "deleted" {
		status = "deleted"
	}
	return postPage(r, 20, `p.author_id=? AND p.status=?`, `p.created_at DESC,p.id DESC`, r.UserID, status)
}
func postPage(r *core.Request, size int, where, order string, args ...any) (any, error) {
	page := pageNumber(r)
	var total int
	if err := r.DB.QueryRow(`SELECT COUNT(*) FROM forum_posts p WHERE `+where, args...).Scan(&total); err != nil {
		return nil, err
	}
	items, err := queryMaps(r.DB, `SELECT `+postColumns+`,p.last_reply_at AS lastReplyAt`+postJoins+` WHERE `+where+` ORDER BY `+order+` LIMIT ? OFFSET ?`, append(args, size, (page-1)*size)...)
	if err != nil {
		return nil, err
	}
	for _, m := range items {
		m["isPinned"] = m["isPinned"] == int64(1)
		m["excerpt"] = excerpt(m["bodyMd"].(string), 120)
		delete(m, "bodyMd")
	}
	return pageResult(items, total, page, size), nil
}

func getPost(r *core.Request) (any, error) {
	items, err := queryMaps(r.DB, `SELECT `+postColumns+`,p.review_state AS reviewState,p.deleted_by AS deletedBy,
 p.updated_at AS updatedAt,p.edited_at AS editedAt,
 EXISTS(SELECT 1 FROM forum_post_likes l WHERE l.user_id=? AND l.post_id=p.id) AS likedByMe,
 (SELECT role FROM forum_board_moderators WHERE board_id=p.board_id AND user_id=?) AS boardRole`+postJoins+` WHERE p.id=?`, r.UserID, r.UserID, r.Param("postId"))
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, core.Missing()
	}
	m := items[0]
	author := r.UserID == m["authorId"]
	b := board{Role: str(m["boardRole"])}
	delete(m, "boardRole")
	m["isPinned"] = m["isPinned"] == int64(1)
	m["likedByMe"] = m["likedByMe"] == int64(1)
	m["canEdit"] = author || b.manage(r)
	m["canDelete"] = author || b.moderate(r)
	m["canModerate"] = b.moderate(r)
	// Deleted posts retain a placeholder. A board role alone never grants
	// access to the contents of a pending review.
	readable := author || r.Role == "admin" || m["reviewState"] == "published" && (m["status"] != "deleted" || b.moderate(r))
	if !readable {
		m["title"] = "（内容不可见）"
		m["bodyMd"] = nil
	}
	return m, nil
}

type postContext struct {
	board
	Author, Status string
}

func readPost(db connection, r *core.Request, id string) (postContext, error) {
	var p postContext
	var boardID string
	err := db.QueryRow(`SELECT author_id,board_id,status FROM forum_posts WHERE id=?`, id).Scan(&p.Author, &boardID, &p.Status)
	if err != nil {
		return p, missing(err)
	}
	p.board, err = readBoard(db, r, boardID, "")
	return p, err
}
func validatePost(title, text string) error {
	if err := checkText(title, "标题", 120, true); err != nil {
		return err
	}
	return checkText(text, "正文", 20000, true)
}
func createPost(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	slug := str(body["boardSlug"])
	if slug == "" {
		return nil, core.Invalid("请先选择分区。")
	}
	ids, _, err := fileInput(body)
	if err != nil {
		return nil, err
	}
	if err := ensureBoards(r); err != nil {
		return nil, err
	}
	return transact(r, 201, func(tx *sql.Tx) (M, error) {
		return insertPost(tx, r, slug, str(body["title"]), str(body["bodyMd"]), ids)
	})
}
func insertPost(tx *sql.Tx, r *core.Request, slug, title, text string, ids []string) (M, error) {
	if err := validatePost(title, text); err != nil {
		return nil, err
	}
	if err := consume(tx, r, "forum_post"); err != nil {
		return nil, err
	}
	b, err := readBoard(tx, r, "", slug)
	if err != nil {
		return nil, err
	}
	if reason := b.postingReason(r); reason != "" {
		return nil, core.Fail(403, "forbidden", reason)
	}
	now, id := core.Now(), core.ID()
	pending, err := recordPost(tx, r, id, b.ID, title, text, now, true)
	if err != nil {
		return nil, err
	}
	if err := attach(tx, postLink, id, r.UserID, ids, now); err != nil {
		return nil, err
	}
	return M{"postId": id, "pendingReview": pending}, nil
}
func editPost(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	title, text, id := str(body["title"]), str(body["bodyMd"]), r.Param("postId")
	if err := validatePost(title, text); err != nil {
		return nil, err
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		p, err := readPost(tx, r, id)
		if err != nil {
			return nil, err
		}
		if p.Author != r.UserID && !p.manage(r) {
			return nil, core.Forbidden()
		}
		if p.Status == "deleted" {
			return nil, core.Invalid("已删除的帖子不能编辑。")
		}
		_, err = recordPost(tx, r, id, p.ID, title, text, core.Now(), false)
		return M{"updated": true}, err
	})
}
func deletePost(r *core.Request) (any, error) {
	id := r.Param("postId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		p, err := readPost(tx, r, id)
		if err != nil {
			return nil, err
		}
		if p.Author != r.UserID && !p.moderate(r) {
			return nil, core.Forbidden()
		}
		now := core.Now()
		_, err = tx.Exec(`UPDATE forum_posts SET status='deleted',deleted_by=?,deleted_at=?,updated_at=? WHERE id=? AND status<>'deleted'`, r.UserID, now, now, id)
		return M{"deleted": true}, err
	})
}
func pinPost(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	pin, ok := body["pinned"].(bool)
	if !ok {
		return nil, core.Invalid("pinned 必须是布尔值。")
	}
	id := r.Param("postId")
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		p, err := readPost(tx, r, id)
		if err != nil {
			return nil, err
		}
		if !p.moderate(r) {
			return nil, core.Forbidden()
		}
		_, err = tx.Exec(`UPDATE forum_posts SET is_pinned=?,updated_at=? WHERE id=?`, pin, core.Now(), id)
		return M{"pinned": pin}, err
	})
}
