package packs

import (
	"database/sql"
	"errors"

	"review/internal/core"
)

func requirePublic(db queryer, id string) error {
	var n int
	return missing(db.QueryRow(`SELECT 1 FROM plugin_pack_releases l JOIN content_entities ce ON ce.id=l.id WHERE l.id=? AND `+visible, id).Scan(&n))
}
func helpfulState(db queryer, id, user string) (M, error) {
	var count int
	var voted bool
	e := db.QueryRow(`SELECT (SELECT count(*) FROM pack_release_helpful_votes WHERE release_id=l.id),EXISTS(SELECT 1 FROM pack_release_helpful_votes WHERE release_id=l.id AND user_id=?) FROM plugin_pack_releases l JOIN content_entities ce ON ce.id=l.id WHERE l.id=? AND `+visible, user, id).Scan(&count, &voted)
	return M{"count": count, "helpful": voted}, missing(e)
}
func helpful(r *request) (any, error) { return helpfulState(r.DB, r.Param("releaseId"), r.UserID) }
func toggleHelpful(r *request, tx *sql.Tx, _ M) (M, error) {
	id := r.Param("releaseId")
	if e := requirePublic(tx, id); e != nil {
		return nil, e
	}
	res, e := tx.Exec(`DELETE FROM pack_release_helpful_votes WHERE user_id=? AND release_id=?`, r.UserID, id)
	if e != nil {
		return nil, e
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, e = tx.Exec(`INSERT INTO pack_release_helpful_votes(user_id,release_id,created_at) VALUES(?,?,?)`, r.UserID, id, core.Now()); e != nil {
			return nil, e
		}
	}
	return helpfulState(tx, id, r.UserID)
}
func toggleFavorite(r *request, tx *sql.Tx, _ M) (M, error) {
	id := r.Param("packId")
	var n int
	if e := tx.QueryRow(`SELECT 1 FROM plugin_pack_releases l JOIN content_entities ce ON ce.id=l.id WHERE l.pack_id=? AND `+visible+` LIMIT 1`, id).Scan(&n); e != nil {
		return nil, missing(e)
	}
	res, e := tx.Exec(`DELETE FROM pack_favorites WHERE user_id=? AND pack_id=?`, r.UserID, id)
	if e != nil {
		return nil, e
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return M{"favorited": false}, nil
	}
	var folder string
	now := core.Now()
	e = tx.QueryRow(`SELECT id FROM favorite_folders WHERE user_id=? AND target_kind='pack' AND is_default=1`, r.UserID).Scan(&folder)
	if errors.Is(e, sql.ErrNoRows) {
		folder = core.ID()
		_, e = tx.Exec(`INSERT INTO favorite_folders(id,user_id,name,target_kind,is_default,created_at,updated_at) VALUES(?,?,'默认收藏夹','pack',1,?,?)`, folder, r.UserID, now, now)
	}
	if e != nil {
		return nil, e
	}
	_, e = tx.Exec(`INSERT INTO pack_favorites(user_id,pack_id,folder_id,created_at) VALUES(?,?,?,?)`, r.UserID, id, folder, now)
	return M{"favorited": true}, e
}

func createReview(r *request, tx *sql.Tx, b M) (M, error) {
	if e := required(b, "title", 120); e != nil {
		return nil, e
	}
	if text(b["bodyMarkdown"]) == "" {
		return nil, invalid("bodyMarkdown", "测评正文不能为空。")
	}
	dsh := `{"kind":"unknown"}`
	if b["dshVersion"] != nil {
		dsh = text(b["dshVersion"])
		if obj, ok := b["dshVersion"].(M); ok {
			dsh = encode(obj)
		}
		if decodeMap(dsh) == nil {
			return nil, invalid("dshVersion", "DSH 版本格式不正确。")
		}
	}
	rid := r.Param("releaseId")
	if e := requirePublic(tx, rid); e != nil {
		return nil, e
	}
	id, revision, now := core.ID(), core.ID(), core.Now()
	if _, e := tx.Exec(`INSERT INTO content_entities(id,content_type,author_id,review_id,created_at,first_published_at,public_updated_at) VALUES(?,'review',?,?,?,?,?)`, id, r.UserID, id, now, now, now); e != nil {
		return nil, e
	}
	if _, e := tx.Exec(`INSERT INTO reviews(id,plugin_id) VALUES(?,NULL)`, id); e != nil {
		return nil, e
	}
	if _, e := tx.Exec(`INSERT INTO pack_reviews(id,release_id,created_at,published_revision_id,latest_submitted_revision_id) VALUES(?,?,?,?,?)`, id, rid, now, revision, revision); e != nil {
		return nil, e
	}
	_, e := tx.Exec(`INSERT INTO pack_review_revisions(id,review_id,revision_number,release_id,title,body_markdown,dsh_version,verdict,evidence_refs,assessment_level,submitted_at) VALUES(?,?,1,?,?,?,?,?,?,?,?)`, revision, id, rid, b["title"], text(b["bodyMarkdown"]), dsh, nullable(text(b["verdict"])), nullable(text(b["evidenceRefs"])), nullable(text(b["assessmentLevel"])), now)
	return M{"reviewId": id}, e
}

const reviewFields = `SELECT pr.id AS reviewId,l.pack_id AS packId,l.title AS packTitle,l.id AS releaseId,l.release_number AS releaseNumber,rc.author_id AS authorId,u.nickname AS authorNickname,rev.title,rev.verdict,rev.assessment_level AS assessmentLevel,rev.submitted_at AS createdAt `
const reviewFrom = ` FROM pack_reviews pr JOIN plugin_pack_releases l ON l.id=pr.release_id JOIN content_entities ce ON ce.id=l.id JOIN pack_review_revisions rev ON rev.id=pr.published_revision_id AND rev.review_id=pr.id AND rev.release_id=l.id JOIN content_entities rc ON rc.id=pr.id JOIN users u ON u.id=rc.author_id WHERE rc.withdrawn_at IS NULL AND rc.hidden_at IS NULL AND ` + visible
const reviewQuery = reviewFields + reviewFrom

func releaseReviews(r *request) (any, error) {
	id := r.Param("releaseId")
	if e := requirePublic(r.DB, id); e != nil {
		return nil, e
	}
	return list(rows(r.DB, reviewQuery+` AND l.id=? AND rev.title LIKE ? ESCAPE '\' ORDER BY rev.submitted_at DESC,pr.id DESC LIMIT 100`, id, searchPattern(r.Query("q"))))
}
func reviewDetail(r *request) (any, error) {
	m, e := one(r.DB, reviewFields+`,rev.body_markdown AS bodyMarkdown,rev.dsh_version AS dshVersion,rev.evidence_refs AS evidenceRefs,rc.withdrawn_at AS withdrawnAt`+reviewFrom+` AND pr.id=?`, r.Param("reviewId"))
	if e != nil {
		return nil, e
	}
	m["bodyHtml"] = core.Markdown(text(m["bodyMarkdown"]))
	return m, nil
}
