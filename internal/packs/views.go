package packs

import (
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"

	"review/internal/core"
)

const visible = `l.release_number IS NOT NULL AND l.review_status='published' AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL`
const summary = `p.id AS packId,u.nickname AS authorNickname,l.title,l.purpose,l.id AS releaseId,l.release_number AS releaseNumber,l.submitted_at AS publishedAt,
 (SELECT count(*) FROM plugin_pack_release_items WHERE release_id=l.id) AS pluginCount,
 (SELECT count(*) FROM pack_favorites WHERE pack_id=p.id) AS favoriteCount`
const joins = ` JOIN plugin_packs p ON p.id=l.pack_id JOIN users u ON u.id=p.author_id `

func searchPattern(s string) string {
	q := []rune(strings.TrimSpace(s))
	if len(q) > 100 {
		q = q[:100]
	}
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(string(q)) + "%"
}
func publicList(r *request) (any, error) {
	page, e := strconv.Atoi(r.Query("page"))
	if e != nil || page < 1 || page > 1<<30 {
		page = 1
	}
	size, e := strconv.Atoi(r.Query("page_size"))
	if e != nil {
		size = 20
	}
	size = max(1, min(50, size))
	q := searchPattern(r.Query("q"))
	const latest = `WITH ranked AS (
 SELECT l.id,l.pack_id,l.title,l.purpose,l.release_number,l.submitted_at,row_number() OVER(PARTITION BY l.pack_id ORDER BY l.release_number DESC) AS rn
 FROM plugin_pack_releases l JOIN content_entities ce ON ce.id=l.id WHERE ` + visible + `)
 `
	const filter = ` FROM ranked l ` + joins + ` WHERE l.rn=1 AND (l.title LIKE ? ESCAPE '\' OR l.purpose LIKE ? ESCAPE '\')`
	var total int
	if e = r.DB.QueryRow(latest+`SELECT count(*)`+filter, q, q).Scan(&total); e != nil {
		return nil, e
	}
	items, e := rows(r.DB, latest+`SELECT `+summary+filter+` ORDER BY l.submitted_at DESC,p.id LIMIT ? OFFSET ?`, q, q, size, (page-1)*size)
	pages := (total + size - 1) / size
	return M{"items": items, "total": total, "page": page, "page_size": size, "total_pages": pages, "has_previous": page > 1, "has_next": page < pages}, e
}
func mine(r *request) (any, error) {
	data, e := rows(r.DB, `SELECT `+summary+`,l.review_status AS reviewStatus,l.review_note AS reviewNote,l.auto_check_result AS autoCheckResult,ce.withdrawn_at AS withdrawn,ce.hidden_at AS hidden
 FROM plugin_pack_releases l JOIN content_entities ce ON ce.id=l.id`+joins+`WHERE p.author_id=? AND l.id=(SELECT id FROM plugin_pack_releases WHERE pack_id=p.id ORDER BY submitted_at DESC,id DESC LIMIT 1) ORDER BY p.created_at DESC,p.id`, r.UserID)
	for _, x := range data {
		flags(x)
	}
	return list(data, e)
}
func queue(r *request) (any, error) {
	return list(rows(r.DB, `SELECT `+summary+`,l.submitted_at AS submittedAt,l.review_note AS reviewNote,l.auto_check_result AS autoCheckResult,l.review_status AS reviewStatus,
 (SELECT count(*) FROM plugin_pack_release_items WHERE release_id=l.id AND install_target IS NOT NULL) AS targetCount,
 (SELECT file_name FROM plugin_pack_release_files WHERE release_id=l.id ORDER BY created_at DESC LIMIT 1) AS fileName
 FROM plugin_pack_releases l `+joins+` WHERE l.review_status='pending' ORDER BY l.submitted_at,l.id`))
}
func flags(x M) { x["withdrawn"] = x["withdrawn"] != nil; x["hidden"] = x["hidden"] != nil }

// Visibility, body, commands and review titles must agree even during withdrawal.
func detail(r *request) (any, error) {
	id := r.Param("packId")
	tx, e := r.DB.BeginTx(r.R.Context(), &sql.TxOptions{ReadOnly: true})
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	pack, e := one(tx, `SELECT p.id AS packId,p.author_id AS authorId,u.nickname AS authorNickname,
 (SELECT count(*) FROM pack_favorites WHERE pack_id=p.id) AS favoriteCount,
 EXISTS(SELECT 1 FROM pack_favorites WHERE pack_id=p.id AND user_id=?) AS favoritedByMe
 FROM plugin_packs p JOIN users u ON u.id=p.author_id WHERE p.id=?`, r.UserID, id)
	if e != nil {
		return nil, e
	}
	pack["favoritedByMe"] = pack["favoritedByMe"] == int64(1)
	private := pack["authorId"] == r.UserID || r.Role == "admin"
	releases, e := rows(tx, `SELECT l.id AS releaseId,l.release_number AS releaseNumber,l.title,l.submitted_at AS submittedAt,ce.withdrawn_at AS withdrawn,ce.hidden_at AS hidden
 FROM plugin_pack_releases l JOIN content_entities ce ON ce.id=l.id WHERE l.pack_id=? AND l.release_number IS NOT NULL AND l.review_status='published' ORDER BY l.release_number DESC`, id)
	if e != nil {
		return nil, e
	}
	if len(releases) == 0 && !private {
		return nil, core.Missing()
	}
	requested, _ := strconv.ParseInt(fallback(r.Query("v"), r.Query("releaseNumber")), 10, 64)
	selected := ""
	unavailable := requested > 0
	fellBack := false
	for i, x := range releases {
		flags(x)
		off := x["withdrawn"] == true || x["hidden"] == true
		if off && !private {
			x["title"] = "（版本不可公开）"
		}
		if requested > 0 {
			if requested == x["releaseNumber"] {
				unavailable = off
				if !off || private {
					selected = text(x["releaseId"])
				}
			}
		} else if selected == "" && !off {
			selected = text(x["releaseId"])
			fellBack = i > 0
		}
	}
	pack["selected"], pack["releases"], pack["requestedUnavailable"], pack["fellBack"] = nil, releases, unavailable, fellBack
	if selected != "" {
		release, e := releaseView(tx, selected, false)
		if e != nil {
			return nil, e
		}
		pack["selected"] = release
		if !unavailable {
			state, e := helpfulState(tx, selected, r.UserID)
			if e != nil {
				return nil, e
			}
			pack["helpful"] = state
		}
	}
	pack["reviews"], e = rows(tx, reviewQuery+` AND l.pack_id=? ORDER BY rev.submitted_at DESC,pr.id DESC LIMIT 100`, id)
	return pack, e
}
func editView(r *request) (any, error) {
	id := r.Param("releaseId")
	tx, e := r.DB.BeginTx(r.R.Context(), &sql.TxOptions{ReadOnly: true})
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	x, e := lookup(tx, id)
	if e != nil {
		return nil, e
	}
	if x.author != r.UserID && r.Role != "admin" {
		return nil, core.Forbidden()
	}
	return releaseView(tx, id, true)
}
func decodeMap(s string) M {
	var m M
	if json.Unmarshal([]byte(s), &m) != nil {
		return nil
	}
	return m
}
func releaseView(db queryer, id string, private bool) (M, error) {
	data, e := one(db, `SELECT l.id AS releaseId,l.pack_id AS packId,l.release_number AS releaseNumber,l.title,l.purpose,l.body_markdown AS bodyMarkdown,l.dsh_version AS dshVersion,l.config_template AS configTemplate,l.test_status AS testStatus,l.test_task AS testTask,l.test_result AS testResult,l.submitted_at AS publishedAt,ce.withdrawn_at AS withdrawn,ce.hidden_at AS hidden,l.review_status AS reviewStatus,l.review_note AS reviewNote,l.auto_check_result AS autoCheckResult
 FROM plugin_pack_releases l JOIN content_entities ce ON ce.id=l.id WHERE l.id=?`, id)
	if e != nil {
		return nil, e
	}
	flags(data)
	data["dshVersion"] = decodeMap(text(data["dshVersion"]))
	data["bodyHtml"] = core.Markdown(text(data["bodyMarkdown"]))
	if !private {
		delete(data, "reviewNote")
		delete(data, "autoCheckResult")
		delete(data, "reviewStatus")
	}
	items, e := rows(db, `SELECT i.plugin_id AS pluginId,i.position,i.purpose,i.display_snapshot AS displaySnapshot,i.plugin_version AS pluginVersion,i.install_target AS installTarget,i.source_url AS sourceUrl,p.plugin_path AS pluginPath,r.full_name AS repositoryFullName,
 c.state AS checkState,c.detail AS checkDetail,c.check_sequence AS checkSequence
 FROM plugin_pack_release_items i JOIN plugins p ON p.id=i.plugin_id JOIN repositories r ON r.id=p.repository_id
 LEFT JOIN plugin_install_checks c ON c.id=(SELECT id FROM plugin_install_checks WHERE release_item_id=i.id ORDER BY check_sequence DESC LIMIT 1)
 WHERE i.release_id=? ORDER BY i.position`, id)
	if e != nil {
		return nil, e
	}
	commands := make([]M, 0, len(items))
	var copyAll []string
	for _, item := range items {
		if !private {
			delete(item, "checkState")
			delete(item, "checkDetail")
			delete(item, "checkSequence")
		}
		snapshot, ver := decodeMap(text(item["displaySnapshot"])), decodeMap(text(item["pluginVersion"]))
		t := target(decodeMap(text(item["installTarget"])))
		item["displaySnapshot"] = snapshot
		for _, key := range []string{"pluginPath", "repositoryFullName"} {
			if snapshot[key] != nil {
				item[key] = snapshot[key]
			}
		}
		name := fallback(text(snapshot["displayName"]), fallback(text(snapshot["repositoryFullName"]), text(item["pluginId"])))
		cmd, reason, label := command(t, ver)
		entry := M{"pluginId": item["pluginId"], "displayName": name, "pluginVersion": ver, "installTarget": t, "sourceUrl": item["sourceUrl"], "command": nullable(cmd), "pendingReason": nullable(reason)}
		commands = append(commands, entry)
		if cmd != "" {
			copyAll = append(copyAll, cmd)
		}
		for key, val := range entry {
			item[key] = val
		}
		item["targetLabel"] = nullable(label)
	}
	data["items"] = items
	data["commands"] = M{"items": commands, "copyAll": strings.Join(copyAll, "\n"), "pendingCount": len(items) - len(copyAll)}
	return data, nil
}
func command(t, ver M) (cmd, reason, label string) {
	const prefix = "dsh plugin --profile <profile> add "
	const exact = " --save-exact"
	if t == nil {
		return "", "安装目标待核实（作者未提供可确认的包名/版本或提交）", ""
	}
	if t["kind"] == "npm" {
		spec := text(t["packageName"]) + "@" + text(t["version"])
		label = "npm：" + spec
		if ver["kind"] != "known" {
			return "", "插件版本未知，不能生成带版本的安装命令", label
		}
		return prefix + spec + exact, "", label
	}
	repo, commit := text(t["repository"]), text(t["commit"])
	label = "GitHub：" + repo + "#" + commit[:7]
	if path := text(t["pluginPath"]); path != "." {
		label += " · 子目录 " + path
	}
	return prefix + "github:" + repo + "#" + commit + exact, "", label
}
