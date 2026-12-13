package member

import (
	"database/sql"
	"math"
	"strconv"
	"strings"
	"unicode/utf16"

	"review/internal/core"
)

func notify(tx *sql.Tx, user, actor, kind, key, detail, href string, now int64) error {
	if user == actor {
		return nil
	}
	_, err := tx.Exec(`INSERT INTO notifications(id,recipient_id,kind,actor_id,deduplication_key,detail,link_url,created_at)
 VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(deduplication_key) DO NOTHING`, core.ID(), user, kind, actor, key, detail, href, now)
	return err
}

func notifications(r *core.Request) (any, error) {
	limit := 20
	if r.R.URL.Query().Has("limit") {
		n, err := strconv.ParseFloat(strings.TrimSpace(r.Query("limit")), 64)
		if err != nil || n < 1 || n > 50 || math.Trunc(n) != n {
			return nil, invalid("limit 必须是 1..50 的整数。", "limit", "取值不合法")
		}
		limit = int(n)
	}
	// A forum reply has no content_entity_id. Resolve the second part of the
	// deduplication key through the reply itself; a hard-deleted reply has no href.
	items, err := list(r.DB, `WITH inbox AS (
  SELECT *,substr(deduplication_key,instr(deduplication_key,':')+1) AS tail
  FROM notifications WHERE recipient_id=? AND (?=0 OR read_at IS NULL)
  ORDER BY created_at DESC,id DESC LIMIT ?
 )
 SELECT n.id,n.kind,n.comment_id AS commentId,n.content_entity_id AS contentEntityId,
 n.read_at AS readAt,n.created_at AS createdAt,u.nickname AS actorNickname,u.avatar_url AS actorAvatarUrl,
 coalesce(n.detail,rev.body,'（内容已不可见）') AS excerpt,
 CASE WHEN n.kind='forum_board_application' THEN '/forum/applications'
 WHEN n.kind IN ('forum_reply','forum_reply_to_reply') THEN '/forum/'||b.slug||'/'||p.id||'#reply-'||fr.id
 WHEN n.link_url IS NOT NULL THEN n.link_url
 WHEN ce.content_type='review' THEN '/reviews/'||ce.id
 WHEN ce.content_type='pack_release' THEN '/packs/'||rel.pack_id||coalesce('?v='||rel.release_number,'') END AS href
 FROM inbox n JOIN users u ON u.id=n.actor_id
 LEFT JOIN content_entities ce ON ce.id=n.content_entity_id
 LEFT JOIN plugin_pack_releases rel ON rel.id=ce.id
 LEFT JOIN comments c ON c.id=n.comment_id LEFT JOIN comment_revisions rev ON rev.id=c.published_revision_id
 LEFT JOIN forum_post_replies fr ON fr.id=substr(n.tail,1,instr(n.tail||':',':')-1)
 LEFT JOIN forum_posts p ON p.id=fr.post_id LEFT JOIN forum_boards b ON b.id=p.board_id
 ORDER BY n.created_at DESC,n.id DESC`, r.UserID, r.Query("unread_only") == "1", limit)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		s := utf16.Encode([]rune(text(item["excerpt"])))
		if len(s) > 80 {
			item["excerpt"] = string(utf16.Decode(s[:80]))
		}
	}
	var unread int
	err = r.DB.QueryRow(`SELECT count(*) FROM notifications WHERE recipient_id=? AND read_at IS NULL`, r.UserID).Scan(&unread)
	return M{"items": items, "unreadCount": unread}, err
}
func markRead(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	all := b["all"] == true
	raw, _ := b["ids"].([]any)
	ids := []any{}
	for _, v := range raw {
		if id, ok := v.(string); ok {
			ids = append(ids, id)
		}
	}
	if !all && len(ids) == 0 {
		return nil, invalid("要么给 ids，要么给 all: true。", "ids", "不能为空")
	}
	if len(ids) > 100 {
		return nil, invalid("一次最多标记 100 条。", "ids", "一次最多 100 条")
	}
	q := `UPDATE notifications SET read_at=? WHERE recipient_id=? AND read_at IS NULL`
	args := []any{core.Now(), r.UserID}
	if !all {
		q += ` AND id<>'' AND id IN (` + placeholders(len(ids)) + `)`
		args = append(args, ids...)
	}
	res, err := r.DB.Exec(q, args...)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	return M{"marked": n}, err
}
