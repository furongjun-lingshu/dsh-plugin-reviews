package community

import (
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"review/internal/core"
)

const featuredSummary = `SELECT c.issue_number AS issueNumber,c.title,c.theme,c.published_at AS publishedAt,c.updated_at AS updatedAt,c.status,
 (SELECT count(*) FROM featured_column_items i WHERE i.column_id=c.id) AS itemCount FROM featured_columns c `

func featuredList(r *request) (any, error) {
	p := pageNumber(r)
	var total int
	if e := r.DB.QueryRow(`SELECT count(*) FROM featured_columns WHERE status='published'`).Scan(&total); e != nil {
		return nil, e
	}
	rows, e := query(r.DB, featuredSummary+`WHERE c.status='published' ORDER BY c.published_at DESC,c.issue_number DESC LIMIT 10 OFFSET ?`, (p-1)*10)
	return page(rows, total, p, 10), e
}
func featuredAdminList(r *request) (any, error) {
	rows, e := query(r.DB, featuredSummary+`ORDER BY c.issue_number DESC`)
	return M{"items": rows}, e
}
func issueNumber(r *request) (int, error) {
	n, e := strconv.Atoi(r.Param("issue"))
	if e != nil || n < 1 {
		return 0, field("期号不合法。", "issue", "正整数")
	}
	return n, nil
}

type column struct {
	id, title, theme, preface, status string
	published                         *int64
	updated, version                  int64
}

func readColumn(db querier, n int) (column, error) {
	var c column
	e := db.QueryRow(`SELECT id,title,theme,preface_md,status,published_at,updated_at,state_version FROM featured_columns WHERE issue_number=?`, n).Scan(&c.id, &c.title, &c.theme, &c.preface, &c.status, &c.published, &c.updated, &c.version)
	if errors.Is(e, sql.ErrNoRows) {
		e = missing("这一期精选不存在。")
	}
	return c, e
}
func featuredDetail(r *request) (any, error) {
	n, e := issueNumber(r)
	if e != nil {
		return nil, e
	}
	c, e := readColumn(r.DB, n)
	if e != nil {
		return nil, e
	}
	if c.status != "published" && r.Role != "admin" {
		return nil, missing("这一期精选还没有发布。")
	}
	items, e := query(r.DB, `SELECT i.id AS itemId,i.plugin_id AS pluginId,i.position,i.summary,i.reason,i.score,i.detail_url AS detailUrl,i.recommended_version AS recommendedVersion,
 p.display_name AS displayName,p.plugin_path AS pluginPath,r.full_name AS repositoryFullName,r.html_url AS htmlUrl,r.owner_avatar_url AS ownerAvatarUrl,r.is_archived AS isArchived,r.availability_state AS availabilityState
 FROM featured_column_items i JOIN plugins p ON p.id=i.plugin_id JOIN repositories r ON r.id=p.repository_id WHERE i.column_id=? ORDER BY i.position,i.id`, c.id)
	if e != nil {
		return nil, e
	}
	for _, item := range items {
		plugin := M{}
		for _, k := range []string{"displayName", "pluginPath", "repositoryFullName", "htmlUrl", "ownerAvatarUrl", "isArchived", "availabilityState"} {
			plugin[k] = item[k]
			delete(item, k)
		}
		plugin["isArchived"] = plugin["isArchived"] == int64(1)
		item["plugin"] = plugin
	}
	return M{"issueNumber": n, "title": c.title, "theme": c.theme, "prefaceMarkdown": c.preface, "status": c.status, "publishedAt": c.published, "updatedAt": c.updated, "stateVersion": c.version, "items": items}, nil
}
func subscription(r *request) (any, error) {
	var subscribed bool
	var e error
	switch r.R.Method {
	case "POST":
		subscribed = true
		_, e = r.DB.Exec(`INSERT INTO featured_subscriptions(user_id,created_at) VALUES(?,?) ON CONFLICT(user_id) DO NOTHING`, r.UserID, core.Now())
	case "DELETE":
		_, e = r.DB.Exec(`DELETE FROM featured_subscriptions WHERE user_id=?`, r.UserID)
	default:
		if r.UserID != "" {
			e = r.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM featured_subscriptions WHERE user_id=?)`, r.UserID).Scan(&subscribed)
		}
	}
	return M{"subscribed": subscribed}, e
}

type draft struct {
	title, theme, preface, key string
	version                    int64
	items                      []any
}

func (d *draft) bind(r *request, create bool) error {
	var b M
	if e := r.Bind(&b); e != nil {
		return e
	}
	_, titleOK := b["title"].(string)
	_, themeOK := b["theme"].(string)
	if !titleOK || !themeOK {
		return field("标题与主题必填。", "title", "必填")
	}
	d.title, d.theme, d.preface = trim(b["title"]), trim(b["theme"]), text(b["prefaceMd"])
	if create {
		d.key = text(b["requestKey"])
		if trim(d.key) == "" {
			return field("缺少请求标识。", "requestKey", "必填")
		}
	} else {
		var ok bool
		d.items, ok = b["items"].([]any)
		if !ok {
			return field("缺少插件清单。", "items", "必填")
		}
		if _, ok = b["expectedVersion"].(float64); !ok {
			return field("缺少预期版本。", "expectedVersion", "必填")
		}
		d.version, ok = integer(b["expectedVersion"])
		if !ok || d.version < 0 {
			return field("缺少预期版本。", "expectedVersion", "非负整数")
		}
		if len(d.items) > 40 {
			return field("一期最多 40 个插件。", "items", "超过上限")
		}
	}
	if d.title == "" || length(d.title) > 80 {
		return field("标题需 1-80 字。", "title", "必填")
	}
	if d.theme == "" || length(d.theme) > 200 {
		return field("主题需 1-200 字。", "theme", "必填")
	}
	if length(d.preface) > 20000 {
		return field("前言过长。", "prefaceMd", "不超过 20000 字")
	}
	return nil
}
func featuredCreate(r *request) (any, error) {
	var d draft
	if e := d.bind(r, true); e != nil {
		return nil, e
	}
	return transaction(r, func(tx *sql.Tx) (any, error) {
		var n int
		e := tx.QueryRow(`SELECT issue_number FROM featured_columns WHERE created_by=? AND request_key=?`, r.UserID, d.key).Scan(&n)
		if e == nil {
			return r.JSON(201, M{"issueNumber": n})
		}
		if !errors.Is(e, sql.ErrNoRows) {
			return nil, e
		}
		now := core.Now()
		e = tx.QueryRow(`INSERT INTO featured_columns(id,issue_number,title,theme,preface_md,created_by,request_key,created_at,updated_at)
 VALUES(?,(SELECT coalesce(max(issue_number),0)+1 FROM featured_columns),?,?,?,?,?,?,?) RETURNING issue_number`, core.ID(), d.title, d.theme, d.preface, r.UserID, d.key, now, now).Scan(&n)
		if e != nil {
			return nil, e
		}
		if e = record(tx, now, "featured.create", d.key, "admin", r.UserID, "featured_column", strconv.Itoa(n), M{"title": d.title, "theme": d.theme}, M{"issue_number": n}, "管理员创建精选专栏草稿"); e != nil {
			return nil, e
		}
		return r.JSON(201, M{"issueNumber": n})
	})
}
func addItem(tx *sql.Tx, cid string, now int64, index int, raw any, seen map[string]bool) error {
	item, _ := raw.(M)
	path := fmt.Sprintf("items[%d].", index)
	id, summary, reason, url := text(item["pluginId"]), trim(item["summary"]), trim(item["reason"]), trim(item["detailUrl"])
	if trim(id) == "" {
		return field("缺少插件标识。", path+"pluginId", "必填")
	}
	var exists bool
	if e := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM plugins WHERE id=?)`, id).Scan(&exists); e != nil {
		return e
	}
	if !exists {
		return field("所选插件不存在。", path+"pluginId", "未知插件")
	}
	if summary == "" || length(summary) > 200 {
		return field("插件简述需 1-200 字。", path+"summary", "必填且不超长")
	}
	if reason == "" || length(reason) > 1000 {
		return field("推荐理由需 1-1000 字。", path+"reason", "必填且不超长")
	}
	score, ok := integer(item["score"])
	if !ok || score < 0 || score > 100 {
		return field("评分是 0-100 的整数。", path+"score", "0-100 整数")
	}
	if url != "" && !strings.HasPrefix(strings.ToLower(url), "https://") {
		return field("链接必须是 https:// 开头。", path+"detailUrl", "只接受 https")
	}
	if length(url) > 2000 {
		return field("链接过长。", path+"detailUrl", "不超过 2000 字")
	}
	if seen[id] {
		return field("同一个插件不能重复加入同一期。", path+"pluginId", "重复")
	}
	seen[id] = true
	_, e := tx.Exec(`INSERT INTO featured_column_items(id,column_id,plugin_id,position,summary,reason,score,detail_url,recommended_version,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, core.ID(), cid, id, index, summary, reason, score, nullable(url), nullable(prefix(trim(item["recommendedVersion"]), 40)), now, now)
	return e
}
func staleIssue(c column, expected any) error {
	return conflict("这一期已被其他窗口修改，请刷新后重试。", M{"current_version": c.version, "expected_version": expected})
}
func featuredSave(r *request) (any, error) {
	n, e := issueNumber(r)
	if e != nil {
		return nil, e
	}
	var d draft
	if e = d.bind(r, false); e != nil {
		return nil, e
	}
	return transaction(r, func(tx *sql.Tx) (any, error) {
		c, e := readColumn(tx, n)
		if e != nil {
			return nil, e
		}
		if c.version != d.version {
			return nil, staleIssue(c, d.version)
		}
		now := core.Now()
		if _, e = tx.Exec(`DELETE FROM featured_column_items WHERE column_id=?`, c.id); e != nil {
			return nil, e
		}
		seen := map[string]bool{}
		for i, item := range d.items {
			if e = addItem(tx, c.id, now, i, item, seen); e != nil {
				return nil, e
			}
		}
		if _, e = tx.Exec(`UPDATE featured_columns SET title=?,theme=?,preface_md=?,state_version=state_version+1,updated_at=? WHERE id=? AND state_version=?`, d.title, d.theme, d.preface, now, c.id, c.version); e != nil {
			return nil, e
		}
		id := strconv.Itoa(n)
		e = record(tx, now, "featured.update", "featured_update:"+id+":"+core.ID(), "admin", r.UserID, "featured_column", id, M{"title": d.title, "theme": d.theme, "items": len(d.items)}, M{"state_version": c.version + 1}, "管理员编辑精选专栏")
		return M{"issueNumber": n, "stateVersion": c.version + 1}, e
	})
}
func featuredDelete(r *request) (any, error) {
	n, e := issueNumber(r)
	if e != nil {
		return nil, e
	}
	return transaction(r, func(tx *sql.Tx) (any, error) {
		c, e := readColumn(tx, n)
		if e != nil {
			return nil, e
		}
		if c.status == "published" {
			return nil, conflict("已发布的期不提供删除（历史链接要能打开）。", M{"issueNumber": n})
		}
		if _, e = tx.Exec(`DELETE FROM featured_columns WHERE id=?`, c.id); e != nil {
			return nil, e
		}
		id := strconv.Itoa(n)
		return M{"deleted": true}, record(tx, core.Now(), "featured.delete", "featured_delete:"+id, "admin", r.UserID, "featured_column", id, M{"title": c.title}, M{"deleted": true}, "管理员删除精选专栏草稿")
	})
}
func featuredPublish(r *request) (any, error) {
	n, e := issueNumber(r)
	if e != nil {
		return nil, e
	}
	var b M
	if e = r.Bind(&b); e != nil {
		return nil, e
	}
	expected, ok := b["expectedVersion"].(float64)
	if !ok {
		return nil, field("缺少预期版本。", "expectedVersion", "必填")
	}
	return transaction(r, func(tx *sql.Tx) (any, error) {
		c, e := readColumn(tx, n)
		if e != nil {
			return nil, e
		}
		if c.status == "published" {
			return nil, conflict("这一期已经发布过了。", M{"issueNumber": n})
		}
		if float64(c.version) != expected {
			return nil, staleIssue(c, expected)
		}
		if trim(c.preface) == "" {
			return nil, field("发布前需要填写前言。", "prefaceMd", "必填")
		}
		var count int
		if e = tx.QueryRow(`SELECT count(*) FROM featured_column_items WHERE column_id=?`, c.id).Scan(&count); e != nil {
			return nil, e
		}
		if count == 0 {
			return nil, field("发布前至少要有 1 个插件。", "items", "至少 1 个")
		}
		now := core.Now()
		if _, e = tx.Exec(`UPDATE featured_columns SET status='published',published_at=?,state_version=state_version+1,updated_at=? WHERE id=? AND status='draft' AND state_version=?`, now, now, c.id, c.version); e != nil {
			return nil, e
		}
		id := strconv.Itoa(n)
		if e = record(tx, now, "featured.publish", "featured_publish:"+id, "admin", r.UserID, "featured_column", id, M{"title": c.title, "items": count}, M{"status": "published"}, "管理员发布精选专栏"); e != nil {
			return nil, e
		}
		subscribers, e := query(tx, `SELECT user_id FROM featured_subscriptions`)
		if e != nil {
			return nil, e
		}
		const system = "00000000-0000-7000-8000-000000000000"
		if len(subscribers) > 0 {
			if _, e = tx.Exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,'系统','user','active',0,0) ON CONFLICT(id) DO NOTHING`, system); e != nil {
				return nil, e
			}
		}
		detail := "精选更新：第 " + id + " 期「" + c.title + "」已发布。主题：" + c.theme
		var notified int64
		for _, s := range subscribers {
			uid := text(s["user_id"])
			delivered, e := notify(tx, now, "featured_published", uid, system, "featured:"+id+":"+uid, detail, "/featured/"+id, nil)
			if e != nil {
				return nil, e
			}
			notified += delivered
		}
		return M{"issueNumber": n, "publishedAt": now, "notified": notified}, nil
	})
}
