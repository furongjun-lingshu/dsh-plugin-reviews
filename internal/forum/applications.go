package forum

import (
	"database/sql"
	"regexp"
	"strings"

	"review/internal/core"
)

const applicationSelect = `SELECT a.id AS applicationId,a.applicant_id AS applicantId,u.nickname AS applicantNickname,
 a.name,a.slug,a.description,a.reason,a.status,a.reviewer_id AS reviewerId,a.review_note AS reviewNote,
 a.created_at AS createdAt,a.reviewed_at AS reviewedAt FROM forum_board_applications a JOIN users u ON u.id=a.applicant_id`

func myApplications(r *core.Request) (any, error) {
	items, err := queryMaps(r.DB, applicationSelect+` WHERE a.applicant_id=? ORDER BY a.created_at DESC,a.id DESC`, r.UserID)
	return M{"items": items}, err
}
func applicationQueue(r *core.Request) (any, error) {
	page, status := pageNumber(r), r.Query("status")
	if status != "approved" && status != "rejected" {
		status = "pending"
	}
	var total int
	if err := r.DB.QueryRow(`SELECT COUNT(*) FROM forum_board_applications WHERE status=?`, status).Scan(&total); err != nil {
		return nil, err
	}
	items, err := queryMaps(r.DB, applicationSelect+` WHERE a.status=? ORDER BY a.created_at,a.id LIMIT 20 OFFSET ?`, status, (page-1)*20)
	return pageResult(items, total, page, 20), err
}

var slugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func submitApplication(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	name, slug, desc, reason := str(body["name"]), strings.ToLower(str(body["slug"])), str(body["description"]), str(body["reason"])
	if err := checkText(name, "分区名称", 60, true); err != nil {
		return nil, err
	}
	if !slugPattern.MatchString(slug) || len(slug) > 60 {
		return nil, core.Invalid("分区标识最多 60 字，只能用英文小写字母、数字与连字符。")
	}
	if err := checkText(desc, "分区描述", 500, false); err != nil {
		return nil, err
	}
	if err := checkText(reason, "申请理由", 1000, true); err != nil {
		return nil, err
	}
	if err := ensureBoards(r); err != nil {
		return nil, err
	}
	return transact(r, 201, func(tx *sql.Tx) (M, error) {
		if err := consume(tx, r, "forum_board_application"); err != nil {
			return nil, err
		}
		var taken, pending bool
		if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM forum_boards WHERE slug=?),EXISTS(SELECT 1 FROM forum_board_applications WHERE slug=? AND status='pending')`, slug, slug).Scan(&taken, &pending); err != nil {
			return nil, err
		}
		if taken {
			return nil, core.Invalid("这个标识已被现有分区占用。")
		}
		if pending {
			return nil, core.Invalid("这个标识已有待审申请。")
		}
		id := core.ID()
		_, err := tx.Exec(`INSERT INTO forum_board_applications(id,applicant_id,name,slug,description,reason,created_at) VALUES(?,?,?,?,?,?,?)`, id, r.UserID, name, slug, desc, reason, core.Now())
		return M{"applicationId": id}, err
	})
}

func reviewApplication(r *core.Request) (any, error) {
	var body M
	if err := r.Bind(&body); err != nil {
		return nil, err
	}
	action, note, id := str(body["action"]), str(body["note"]), r.Param("applicationId")
	if action != "approve" && action != "reject" {
		return nil, core.Invalid("action 必须是 approve 或 reject。")
	}
	if err := checkText(note, "审核意见", 1000, action == "reject"); err != nil {
		return nil, err
	}
	return transact(r, 200, func(tx *sql.Tx) (M, error) {
		var applicant, name, slug, desc, status string
		err := tx.QueryRow(`SELECT applicant_id,name,slug,description,status FROM forum_board_applications WHERE id=?`, id).Scan(&applicant, &name, &slug, &desc, &status)
		if err != nil {
			return nil, missing(err)
		}
		if status != "pending" {
			return nil, core.Invalid("该申请已经处理过了。")
		}
		now := core.Now()
		result := M{"rejected": true}
		status = "rejected"
		detail := "分区申请「" + name + "」未通过：" + note
		if action == "approve" {
			boardID := core.ID()
			inserted, err := tx.Exec(`INSERT INTO forum_boards(id,slug,name,description,owner_id,created_by,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(slug) DO NOTHING`, boardID, slug, name, desc, applicant, r.UserID, now, now)
			if err != nil {
				return nil, err
			}
			if n, err := inserted.RowsAffected(); err != nil {
				return nil, err
			} else if n == 0 {
				return nil, core.Invalid("这个标识已被现有分区占用，请让申请人换个标识。")
			}
			if _, err = tx.Exec(`INSERT INTO forum_board_moderators(board_id,user_id,role,granted_by,created_at) VALUES(?,?,'owner',?,?)`, boardID, applicant, r.UserID, now); err != nil {
				return nil, err
			}
			status = "approved"
			result = M{"boardId": boardID}
			detail = "分区「" + name + "」已通过审核，你可以开始发帖了。"
			if note != "" {
				detail += "附言：" + note
			}
		}
		if _, err = tx.Exec(`UPDATE forum_board_applications SET status=?,reviewer_id=?,review_note=?,reviewed_at=? WHERE id=?`, status, r.UserID, nullable(note), now, id); err != nil {
			return nil, err
		}
		return result, notify(tx, r.UserID, applicant, "forum_board_application", "forum_board_application:"+id, detail, now)
	})
}
