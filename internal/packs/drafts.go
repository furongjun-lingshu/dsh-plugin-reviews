package packs

import (
	"database/sql"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"review/internal/core"
)

var (
	npmName = regexp.MustCompile(`^(?:@[a-z0-9][a-z0-9._-]*/)?[a-z0-9][a-z0-9._-]*$`)
	// Only inert version/tag characters can appear in a copyable command.
	npmVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]{0,63}$`)
	repoName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9._-]+$`)
	sha        = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

func target(raw any) M {
	t, _ := raw.(M)
	switch t["kind"] {
	case "npm":
		n, v := text(t["packageName"]), text(t["version"])
		if npmName.MatchString(n) && npmVersion.MatchString(v) {
			return M{"kind": "npm", "packageName": n, "version": v}
		}
	case "github":
		repo, commit, path := text(t["repository"]), strings.ToLower(text(t["commit"])), fallback(text(t["pluginPath"]), ".")
		if !repoName.MatchString(repo) || !sha.MatchString(commit) || strings.HasSuffix(repo, "/.") || strings.HasSuffix(repo, "/..") || strings.ContainsAny(path, "\\\x00\r\n") || strings.HasPrefix(path, "/") {
			return nil
		}
		for _, part := range strings.Split(path, "/") {
			if part == ".." {
				return nil
			}
		}
		return M{"kind": "github", "repository": repo, "commit": commit, "pluginPath": path}
	}
	return nil
}

func version(v any, field string) (string, error) {
	obj, _ := v.(M)
	if obj["kind"] == "unknown" {
		return `{"kind":"unknown"}`, nil
	}
	value := text(obj["value"])
	if obj["kind"] != "known" || value == "" || length(value) > 100 {
		return "", invalid(field, "版本须明确未知或提供 1–100 个字符的版本值。")
	}
	clean := M{"kind": "known", "value": value}
	if s := text(obj["source"]); s != "" {
		clean["source"] = s
	}
	return encode(clean), nil
}

type release struct {
	id, pack, author, status string
	number, auto, note       any
}

func lookup(db queryer, id string) (release, error) {
	var x release
	err := db.QueryRow(`SELECT l.id,l.pack_id,p.author_id,l.review_status,l.release_number,l.auto_check_result,l.review_note FROM plugin_pack_releases l JOIN plugin_packs p ON p.id=l.pack_id WHERE l.id=?`, id).Scan(&x.id, &x.pack, &x.author, &x.status, &x.number, &x.auto, &x.note)
	return x, missing(err)
}
func owned(r *request, tx *sql.Tx) (release, error) {
	x, e := lookup(tx, r.Param("releaseId"))
	if e == nil && x.author != r.UserID {
		e = core.Forbidden()
	}
	return x, e
}
func (x release) editable() error {
	if x.number != nil || x.status == "published" {
		return core.Conflict("已发布版本不可原地修改；请发布新版本。")
	}
	if x.status == "pending" {
		return core.Conflict("版本正在审核中。")
	}
	return nil
}

func createDraft(r *request, tx *sql.Tx, b M) (M, error) {
	id, pid, now := core.ID(), r.Param("packId"), core.Now()
	if pid == "" {
		pid = core.ID()
		if _, e := tx.Exec(`INSERT INTO plugin_packs(id,author_id,created_at) VALUES(?,?,?)`, pid, r.UserID, now); e != nil {
			return nil, e
		}
	} else {
		var author string
		if e := tx.QueryRow(`SELECT author_id FROM plugin_packs WHERE id=?`, pid).Scan(&author); e != nil {
			return nil, missing(e)
		}
		if author != r.UserID {
			return nil, core.Forbidden()
		}
	}
	if _, e := tx.Exec(`INSERT INTO content_entities(id,content_type,author_id,pack_release_id,created_at) VALUES(?,'pack_release',?,?,?)`, id, r.UserID, id, now); e != nil {
		return nil, e
	}
	return M{"packId": pid, "releaseId": id}, saveDraft(tx, id, pid, b, now, true)
}
func editDraft(r *request, tx *sql.Tx, b M) (M, error) {
	x, err := owned(r, tx)
	if err != nil {
		return nil, err
	}
	if err = x.editable(); err != nil {
		return nil, err
	}
	return M{"releaseId": x.id}, saveDraft(tx, x.id, x.pack, b, core.Now(), false)
}
func saveDraft(tx *sql.Tx, id, pid string, b M, now int64, create bool) error {
	for _, field := range []struct {
		key   string
		limit int
	}{{"title", 80}, {"purpose", 2000}, {"bodyMarkdown", 200000}} {
		if e := required(b, field.key, field.limit); e != nil {
			return e
		}
	}
	dsh, e := version(b["dshVersion"], "dshVersion")
	if e != nil {
		return e
	}
	config := text(b["configTemplate"])
	if length(config) > 20000 {
		return invalid("configTemplate", "配置模板最多 20000 个字符。")
	}
	status := "untested"
	var task, result any
	if b["testStatus"] == "tested" {
		status = "tested"
		for _, k := range []string{"testTask", "testResult"} {
			if e = required(b, k, 2000); e != nil {
				return e
			}
		}
		task, result = b["testTask"], b["testResult"]
	}
	items, _ := b["items"].([]any)
	if len(items) < 1 || len(items) > 50 {
		return invalid("items", "整合包必须包含 1–50 个插件。")
	}
	args := []any{b["title"], b["purpose"], b["bodyMarkdown"], dsh, nullable(config), status, task, result, now, id}
	if create {
		_, e = tx.Exec(`INSERT INTO plugin_pack_releases(title,purpose,body_markdown,dsh_version,config_template,test_status,test_task,test_result,submitted_at,id,pack_id,review_status) VALUES(?,?,?,?,?,?,?,?,?,?,?,'draft')`, append(args, pid)...)
	} else {
		_, e = tx.Exec(`UPDATE plugin_pack_releases SET title=?,purpose=?,body_markdown=?,dsh_version=?,config_template=?,test_status=?,test_task=?,test_result=?,submitted_at=? WHERE id=?`, args...)
		if e == nil {
			_, e = tx.Exec(`DELETE FROM plugin_pack_release_items WHERE release_id=?`, id)
		}
	}
	if e != nil {
		return e
	}
	seen := map[string]bool{}
	for i, raw := range items {
		item, _ := raw.(M)
		field := fmt.Sprintf("items[%d].", i)
		plugin := text(item["pluginId"])
		if plugin == "" || seen[plugin] {
			return invalid(field+"pluginId", "插件不能为空或重复。")
		}
		seen[plugin] = true
		var path, full string
		if e = tx.QueryRow(`SELECT p.plugin_path,r.full_name FROM plugins p JOIN repositories r ON r.id=p.repository_id WHERE p.id=?`, plugin).Scan(&path, &full); e != nil {
			return missing(e)
		}
		snap := encode(M{"pluginPath": path, "repositoryFullName": full, "displayName": nil})
		ver, e := version(item["pluginVersion"], field+"pluginVersion")
		if e != nil {
			return e
		}
		purpose, source := text(item["purpose"]), text(item["sourceUrl"])
		if length(purpose) > 200 {
			return invalid(field+"purpose", "插件作用说明最多 200 字。")
		}
		if source != "" {
			u, e := url.Parse(source)
			if e != nil || length(source) > 500 || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
				return invalid(field+"sourceUrl", "来源链接必须是 http(s) 地址（≤500 字）。")
			}
		}
		var install any
		if item["installTarget"] != nil {
			t := target(item["installTarget"])
			if t == nil {
				return invalid(field+"installTarget", "安装目标格式不合法，无法确认请留空。")
			}
			install = encode(t)
		}
		if _, e = tx.Exec(`INSERT INTO plugin_pack_release_items(id,release_id,plugin_id,position,purpose,display_snapshot,plugin_version,install_target,source_url) VALUES(?,?,?,?,?,?,?,?,?)`, core.ID(), id, plugin, i, nullable(purpose), snap, ver, install, nullable(source)); e != nil {
			return e
		}
	}
	return nil
}
func deleteDraft(r *request, tx *sql.Tx, _ M) (M, error) {
	x, e := owned(r, tx)
	if e != nil {
		return nil, e
	}
	if x.number != nil || x.status == "published" {
		return nil, core.Conflict("已发布版本只能撤回，不能删除。")
	}
	// Keep delivered messages, but remove their FK before deleting the unpublished anchor.
	for _, q := range []string{`UPDATE notifications SET content_entity_id=NULL WHERE content_entity_id=? AND kind='moderation_result'`, `DELETE FROM plugin_pack_releases WHERE id=?`, `DELETE FROM content_entities WHERE id=?`} {
		if _, e = tx.Exec(q, x.id); e != nil {
			return nil, e
		}
	}
	_, e = tx.Exec(`DELETE FROM plugin_packs WHERE id=? AND NOT EXISTS(SELECT 1 FROM plugin_pack_releases WHERE pack_id=?)`, x.pack, x.pack)
	return M{"deleted": true}, e
}
func withdraw(r *request, tx *sql.Tx, b M) (M, error) {
	x, e := owned(r, tx)
	if e != nil {
		return nil, e
	}
	if x.pack != r.Param("packId") || x.number == nil || x.status != "published" {
		return nil, core.Missing()
	}
	now := core.Now()
	res, e := tx.Exec(`UPDATE content_entities SET withdrawn_at=?,withdrawal_reason=?,visibility_control_version=visibility_control_version+1 WHERE id=? AND withdrawn_at IS NULL AND hidden_at IS NULL`, now, fallback(text(b["reason"]), "作者撤回（未填写原因）"), x.id)
	if e != nil {
		return nil, e
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, core.Conflict("这个版本已经不可公开了。")
	}
	return M{"withdrawnAt": now}, nil
}
