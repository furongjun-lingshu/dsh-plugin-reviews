package forum

import (
	"database/sql"
	"strings"

	"review/internal/core"
)

type board struct {
	ID, Slug, Name, Description, Policy, Status, Owner string
	Official                                           bool
	CreatedAt                                          int64
	Role, Rule                                         string // caller's membership and posting rule, scoped to this board
}

const boardSelect = `SELECT b.id,b.slug,b.name,b.description,b.posting_policy,b.status,COALESCE(b.owner_id,''),
 b.is_official,b.created_at,COALESCE(m.role,''),COALESCE(rule.mode,'')
 FROM forum_boards b LEFT JOIN forum_board_moderators m ON m.board_id=b.id AND m.user_id=?
 LEFT JOIN forum_board_posting_rules rule ON rule.board_id=b.id AND rule.user_id=?`

func (b *board) scan(row interface{ Scan(...any) error }) error {
	return row.Scan(&b.ID, &b.Slug, &b.Name, &b.Description, &b.Policy, &b.Status, &b.Owner, &b.Official, &b.CreatedAt, &b.Role, &b.Rule)
}

func readBoard(db connection, r *core.Request, id, slug string) (board, error) {
	where, key := " WHERE b.id=?", id
	if id == "" {
		where, key = " WHERE b.slug=?", strings.ToLower(strings.TrimSpace(slug))
	}
	var b board
	err := b.scan(db.QueryRow(boardSelect+where, r.UserID, r.UserID, key))
	return b, missing(err)
}
func (b board) manage(r *core.Request) bool   { return r.Role == "admin" || b.Role == "owner" }
func (b board) moderate(r *core.Request) bool { return b.manage(r) || b.Role == "moderator" }
func (b board) postingReason(r *core.Request) string {
	switch {
	case r.UserID == "":
		return "请先登录。"
	case r.Status == "disabled":
		return "该用户账户不可用。"
	case b.Status == "archived":
		return "该分区已归档，只能阅读。"
	case b.manage(r):
		return ""
	case b.Rule == "deny":
		return "你已被限制在该分区发帖。"
	case b.Policy == "admin_only":
		return "该分区仅管理员可发帖。"
	case b.Policy == "whitelist" && b.Rule != "allow":
		return "该分区仅白名单用户可发帖。"
	default:
		return ""
	}
}
func (b board) view(r *core.Request) M {
	return M{"boardId": b.ID, "slug": b.Slug, "name": b.Name, "description": b.Description, "postingPolicy": b.Policy, "status": b.Status, "ownerId": nullable(b.Owner), "isOfficial": b.Official, "createdAt": b.CreatedAt, "canPost": b.postingReason(r) == ""}
}

// A fresh installation has no user for the seed boards' created_by FK. Seed
// both in one statement once a user exists, without writing on normal reads.
func ensureBoards(r *core.Request) error {
	var need bool
	if err := r.DB.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM forum_boards) AND EXISTS(SELECT 1 FROM users)`).Scan(&need); err != nil || !need {
		return err
	}
	now := core.Now()
	_, err := r.DB.Exec(`WITH seeds(id,slug,name,description,posting_policy,is_official) AS (VALUES
 (?, 'announcements','测评站官方公告','站方发布的公告与说明。','admin_only',1),
 (?, 'general','综合讨论','插件、评测、整合包之外的一切，都可以在这里聊。','everyone',0))
 INSERT INTO forum_boards(id,slug,name,description,posting_policy,is_official,created_by,created_at,updated_at)
 SELECT seeds.*,u.id,?,? FROM seeds CROSS JOIN (SELECT id FROM users ORDER BY created_at,id LIMIT 1) u
 WHERE NOT EXISTS(SELECT 1 FROM forum_boards) ON CONFLICT(slug) DO NOTHING`, core.ID(), core.ID(), now, now)
	return err
}
func listBoards(r *core.Request) (any, error) {
	if err := ensureBoards(r); err != nil {
		return nil, err
	}
	rows, err := r.DB.Query(boardSelect+` ORDER BY b.is_official DESC,b.status='archived',b.name`, r.UserID, r.UserID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []M{}
	for rows.Next() {
		var b board
		if err := b.scan(rows); err != nil {
			return nil, err
		}
		items = append(items, b.view(r))
	}
	return M{"items": items}, rows.Err()
}
func getBoard(r *core.Request) (any, error) {
	if err := ensureBoards(r); err != nil {
		return nil, err
	}
	b, err := readBoard(r.DB, r, "", r.Param("slug"))
	if err != nil {
		return nil, err
	}
	v := b.view(r)
	v["access"] = M{"allowed": v["canPost"], "reason": b.postingReason(r)}
	return v, nil
}
func boardMembers(r *core.Request) (any, error) {
	b, err := readBoard(r.DB, r, r.Param("boardId"), "")
	if err != nil {
		return nil, err
	}
	if !b.moderate(r) {
		return nil, core.Forbidden()
	}
	members, err := queryMaps(r.DB, `SELECT m.user_id AS userId,u.nickname,u.avatar_url AS avatarUrl,m.role,m.granted_by AS grantedBy,m.created_at AS createdAt
 FROM forum_board_moderators m JOIN users u ON u.id=m.user_id WHERE m.board_id=? ORDER BY m.role='moderator',m.created_at`, b.ID)
	return M{"boardId": b.ID, "myRole": nullable(b.Role), "members": members}, err
}

func manageBoard(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	action, user := str(body["action"]), str(body["userId"])
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		b, err := readBoard(tx, r, r.Param("boardId"), "")
		if err != nil {
			return nil, err
		}
		if !b.manage(r) {
			return nil, core.Forbidden()
		}
		if (action == "transfer_owner" || action == "set_status") && r.Role != "admin" {
			return nil, core.Forbidden()
		}
		now := core.Now()
		switch action {
		case "set_status":
			status := str(body["status"])
			if status != "active" && status != "archived" {
				return nil, core.Invalid("status 只能是 active / archived。")
			}
			if b.Official && status == "archived" {
				return nil, core.Invalid("官方分区不能被归档。")
			}
			_, err = tx.Exec(`UPDATE forum_boards SET status=?,updated_at=? WHERE id=?`, status, now, b.ID)
		case "set_posting_policy":
			policy := str(body["policy"])
			if policy != "admin_only" && policy != "everyone" && policy != "whitelist" {
				return nil, core.Invalid("policy 只能是 everyone / whitelist / admin_only。")
			}
			if b.Official && policy != "admin_only" {
				return nil, core.Invalid("官方分区的发帖策略固定为仅管理员。")
			}
			_, err = tx.Exec(`UPDATE forum_boards SET posting_policy=?,updated_at=? WHERE id=?`, policy, now, b.ID)
		case "set_posting_rule", "appoint_moderator", "remove_moderator", "transfer_owner":
			if user == "" {
				return nil, core.Invalid("缺少 userId。")
			}
			err = b.changeMember(tx, r, action, user, body, now)
		default:
			return nil, core.Invalid("未知动作。")
		}
		return M{"ok": true}, err
	})
}
func (b board) changeMember(tx *sql.Tx, r *core.Request, action, user string, body M, now int64) error {
	mode, specified := body["mode"]
	if action == "set_posting_rule" && specified && mode == nil {
		_, err := tx.Exec(`DELETE FROM forum_board_posting_rules WHERE board_id=? AND user_id=?`, b.ID, user)
		return err
	}
	var status, role string
	err := tx.QueryRow(`SELECT u.account_status,COALESCE(m.role,'') FROM users u LEFT JOIN forum_board_moderators m ON m.user_id=u.id AND m.board_id=? WHERE u.id=?`, b.ID, user).Scan(&status, &role)
	if err == sql.ErrNoRows {
		if action == "remove_moderator" {
			return nil
		}
		return core.Invalid("找不到该用户。")
	}
	if err != nil {
		return err
	}
	switch action {
	case "set_posting_rule":
		if str(mode) != "allow" && str(mode) != "deny" {
			return core.Invalid("mode 只能是 allow / deny / null。")
		}
		_, err = tx.Exec(`INSERT INTO forum_board_posting_rules(board_id,user_id,mode,created_by,created_at) VALUES(?,?,?,?,?)
 ON CONFLICT(board_id,user_id) DO UPDATE SET mode=excluded.mode,created_by=excluded.created_by`, b.ID, user, str(mode), r.UserID, now)
	case "appoint_moderator":
		if status != "active" {
			return core.Invalid("该用户账户不可用。")
		}
		if role == "owner" {
			return core.Invalid("对方已是本区区长。")
		}
		if role == "moderator" {
			return nil
		}
		_, err = tx.Exec(`INSERT INTO forum_board_moderators(board_id,user_id,role,granted_by,created_at) VALUES(?,?,'moderator',?,?)`, b.ID, user, r.UserID, now)
	case "remove_moderator":
		if role == "" {
			return nil
		}
		if user == r.UserID {
			return core.Invalid("不能撤销自己的身份，请先转移区长身份。")
		}
		if role == "owner" && r.Role != "admin" {
			return core.Forbidden()
		}
		if _, err = tx.Exec(`DELETE FROM forum_board_moderators WHERE board_id=? AND user_id=?`, b.ID, user); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE forum_boards SET owner_id=NULL,updated_at=? WHERE id=? AND owner_id=?`, now, b.ID, user)
	case "transfer_owner":
		if b.Owner == user && role == "owner" {
			return nil
		}
		if _, err = tx.Exec(`UPDATE forum_board_moderators SET role='moderator' WHERE board_id=? AND role='owner'`, b.ID); err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO forum_board_moderators(board_id,user_id,role,granted_by,created_at) VALUES(?,?,'owner',?,?)
 ON CONFLICT(board_id,user_id) DO UPDATE SET role='owner',granted_by=excluded.granted_by`, b.ID, user, r.UserID, now); err != nil {
			return err
		}
		_, err = tx.Exec(`UPDATE forum_boards SET owner_id=?,updated_at=? WHERE id=?`, user, now, b.ID)
	}
	return err
}
