package member

import (
	"database/sql"
	"fmt"
	"strings"

	"review/internal/core"
)

const pluginColumns = `o.id AS ownershipId,o.plugin_id AS pluginId,p.plugin_path AS pluginPath,
 r.full_name AS repositoryFullName,r.html_url AS repositoryHtmlUrl,p.display_name AS displayName,
 r.owner_login AS ownerLogin,r.is_archived AS isArchived,o.status AS ownershipStatus,o.source AS ownershipSource,
 CASE WHEN o.status='rejected' THEN o.claimed_note END AS reviewNote,o.created_at AS createdAt`
const pluginFrom = ` FROM plugin_ownerships o JOIN plugins p ON p.id=o.plugin_id JOIN repositories r ON r.id=p.repository_id JOIN users u ON u.id=o.user_id `

func pluginList(db *sql.DB, query, arg string) ([]M, error) {
	items, err := list(db, query, arg)
	for _, i := range items {
		i["isArchived"] = i["isArchived"] == int64(1)
	}
	return items, err
}
func myPlugins(r *core.Request) (any, error) {
	if r.UserID == "" {
		return M{"authenticated": false, "plugins": []M{}}, nil
	}
	items, err := pluginList(r.DB, "SELECT "+pluginColumns+pluginFrom+`WHERE o.user_id=? ORDER BY o.created_at DESC,o.id`, r.UserID)
	return M{"authenticated": true, "plugins": items}, err
}
func ownershipQueue(r *core.Request) (any, error) {
	status := r.Query("status")
	switch status {
	case "all", "verified", "rejected":
	default:
		status = "pending"
	}
	items, err := pluginList(r.DB, "SELECT "+pluginColumns+`,o.user_id AS userId,u.nickname AS userNickname,o.claimed_note AS claimedNote`+pluginFrom+`WHERE ?1='all' OR o.status=?1 ORDER BY o.created_at,o.id`, status)
	return M{"status": status, "items": items}, err
}
func claim(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	note := strings.TrimSpace(text(b["note"]))
	if jsLen(note) > 500 {
		return nil, invalid("认领说明最多 500 字。", "note", "超长")
	}
	plugin := r.Param("pluginId")
	status, source := "pending", "claimed"
	var matched bool
	err := core.Transaction(r, func(tx *sql.Tx) error {
		err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM external_identities ei JOIN repositories repo ON repo.id=p.repository_id
    WHERE ei.user_id=? AND ei.provider='github' AND lower(ei.provider_username)=lower(repo.owner_login))
    FROM plugins p WHERE p.id=?`, r.UserID, plugin).Scan(&matched)
		if err == sql.ErrNoRows {
			return unavailable("插件不存在。")
		}
		if err != nil {
			return err
		}
		if matched {
			taken, err := exists(tx, `SELECT 1 FROM plugin_ownerships WHERE plugin_id=? AND status='verified' AND user_id<>?`, plugin, r.UserID)
			if err != nil {
				return err
			}
			if taken {
				return core.Conflict("这个插件已经归属其他用户，不能自动认领。如有异议请联系管理员。")
			}
			status, source = "verified", "github_match"
		}
		var current string
		err = tx.QueryRow(`SELECT status FROM plugin_ownerships WHERE plugin_id=? AND user_id=?`, plugin, r.UserID).Scan(&current)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		switch current {
		case "verified":
			return core.Conflict("这个插件已经在你名下。")
		case "pending":
			return core.Conflict("认领正在审核中，请等待管理员处理。")
		}
		// A rejected claim reuses the same ownership row, not its last review metadata.
		_, err = tx.Exec(`INSERT INTO plugin_ownerships(id,plugin_id,user_id,source,status,claimed_note,created_at) VALUES(?,?,?,?,?,?,?)
    ON CONFLICT(plugin_id,user_id) DO UPDATE SET source=excluded.source,status=excluded.status,claimed_note=excluded.claimed_note,
    reviewer_id=NULL,reviewed_at=NULL,created_at=excluded.created_at`, core.ID(), plugin, r.UserID, source, status, optional(note), core.Now())
		return err
	})
	if err != nil {
		return nil, err
	}
	return r.JSON(201, M{"status": status, "autoVerified": matched})
}

func decisionInput(r *core.Request, positive string) (string, string, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return "", "", err
	}
	d, note := text(b["decision"]), strings.TrimSpace(text(b["note"]))
	if d != positive && d != "reject" {
		return "", "", invalid("decision 必须是 "+positive+" 或 reject。", "decision", "不合法")
	}
	if d == "reject" && note == "" {
		return "", "", invalid("驳回时必须填写理由。", "note", "驳回理由不能为空")
	}
	if jsLen(note) > 500 {
		return "", "", invalid("理由最多 500 字。", "note", "超长")
	}
	return d, note, nil
}
func reviewClaim(r *core.Request) (any, error) {
	d, note, err := decisionInput(r, "verify")
	if err != nil {
		return nil, err
	}
	id := r.Param("ownershipId")
	err = core.Transaction(r, func(tx *sql.Tx) error {
		var user, status, plugin string
		err := tx.QueryRow(`SELECT user_id,status,plugin_id FROM plugin_ownerships WHERE id=?`, id).Scan(&user, &status, &plugin)
		if err == sql.ErrNoRows {
			return unavailable("认领记录不存在。")
		}
		if err != nil {
			return err
		}
		if status != "pending" {
			return core.Conflict("这条认领已经处理过了。")
		}
		now := core.Now()
		result, detail := "rejected", "你认领的插件未通过审核："+note
		if d == "verify" {
			taken, err := exists(tx, `SELECT 1 FROM plugin_ownerships WHERE plugin_id=? AND status='verified'`, plugin)
			if err != nil {
				return err
			}
			if taken {
				return core.Conflict("这个插件已经有归属人了，请先处理那一条。")
			}
			result, detail = "approved", "你认领的插件已通过审核，可以在「我的插件」里看到。"
			status = "verified"
		} else {
			status = "rejected"
		}
		_, err = tx.Exec(`UPDATE plugin_ownerships SET status=?,reviewer_id=?,reviewed_at=?,
   claimed_note=CASE WHEN ?='rejected' THEN ? ELSE claimed_note END WHERE id=?`, status, r.UserID, now, status, note, id)
		if err != nil {
			return err
		}
		key := fmt.Sprintf("plugin_claim:%s:%s:%s:%d", id, user, result, now)
		return notify(tx, user, r.UserID, "plugin_claim_result", key, detail, "/me/my-plugins", now)
	})
	return M{"ownershipId": id, "decision": d}, err
}
