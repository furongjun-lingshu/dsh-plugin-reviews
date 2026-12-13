package site

import (
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"review/internal/catalog"
	"review/internal/core"
)

func init() { registerPages(directoryPages) }
func directoryPages(s *Site) {
	s.Page("/", core.Public, "DSH 插件评测", "directory-home", directoryHome)
	s.Page("/spec", core.Public, "测评规范", "directory-spec", func(*core.Request) (any, error) { return core.M{}, nil })
	s.Page("/plugins", core.Public, "插件目录", "directory-plugins", directoryPlugins)
	s.Page("/plugins/new", core.Public, "提交插件", "directory-submit", func(r *core.Request) (any, error) { return core.M{"user": r.UserID}, nil })
	s.Page("/plugins/{pluginId}", core.Public, "插件详情", "directory-plugin", directoryPlugin)
	s.Page("/packs", core.Public, "整合包", "directory-packs", directoryPacks)
	s.Page("/packs/{packId}", core.Public, "整合包详情", "directory-pack", directoryPack)
	s.Page("/packs/{packId}/review/new", core.User, "写整合包测评", "directory-review", directoryPackView)
	s.Page("/me/packs", core.User, "我的整合包", "directory-mine", func(r *core.Request) (any, error) {
		if r.Query("tab") == "favorites" {
			http.Redirect(r.W, r.R, "/me/favorites/packs", http.StatusTemporaryRedirect)
			return core.Written, nil
		}
		return api(r, "/api/me/packs")
	})
	s.Page("/me/packs/new", core.User, "新建整合包", "directory-new", directoryNew)
	s.Page("/me/packs/releases/{releaseId}/edit", core.User, "编辑整合包", "directory-edit", directoryEdit)
	s.Page("/admin/packs", core.Admin, "整合包审核", "directory-admin", func(r *core.Request) (any, error) {
		data, e := api(r, "/api/admin/packs")
		if e != nil {
			return nil, e
		}
		data["appeals"], e = api(r, "/api/admin/pack-appeals")
		return data, e
	})
}

func directorySetting(db *sql.DB, key string, fallback, low, high int) (int, error) {
	var raw string
	e := db.QueryRow(`SELECT value FROM site_settings WHERE key=?`, key).Scan(&raw)
	if errors.Is(e, sql.ErrNoRows) {
		return fallback, nil
	}
	if e != nil {
		return 0, e
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < low || n > high {
		return fallback, nil
	}
	return n, nil
}

// Both lists require the currently published revision belonging to this review.
func directoryReviews(db *sql.DB, plugin string, limit int) ([]core.M, error) {
	query := `SELECT r.id,v.title,r.plugin_id,c.public_updated_at,r.source_kind,coalesce(p.display_name,s.full_name),p.plugin_path
 FROM reviews r JOIN content_entities c ON c.id=r.id JOIN review_revisions v ON v.id=r.published_revision_id AND v.review_id=r.id
 LEFT JOIN plugins p ON p.id=r.plugin_id LEFT JOIN repositories s ON s.id=p.repository_id
 WHERE c.hidden_at IS NULL AND c.withdrawn_at IS NULL`
	var args []any
	if plugin != "" {
		query += ` AND r.plugin_id=?`
		args = append(args, plugin)
	}
	rows, e := db.Query(query+` ORDER BY c.public_updated_at DESC,r.id LIMIT ?`, append(args, limit)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var result []core.M
	for rows.Next() {
		var id, title, kind string
		var pid, name, path sql.NullString
		var updated any
		if e = rows.Scan(&id, &title, &pid, &updated, &kind, &name, &path); e != nil {
			return nil, e
		}
		label := name.String
		if path.Valid && path.String != "." {
			label += " / " + path.String
		}
		result = append(result, core.M{"id": id, "title": title, "plugin": pid.String, "label": label, "updated": updated, "kind": kind})
	}
	return result, rows.Err()
}
func directoryHome(r *core.Request) (any, error) {
	reviewCount, e := directorySetting(r.DB, "home.latest_review_count", 12, 1, 24)
	if e != nil {
		return nil, e
	}
	pluginCount, e := directorySetting(r.DB, "home.recent_plugin_count", 12, 1, 24)
	if e != nil {
		return nil, e
	}
	reviews, e := directoryReviews(r.DB, "", reviewCount)
	if e != nil {
		return nil, e
	}
	data, e := catalog.List(r.DB, url.Values{"page_size": {strconv.Itoa(pluginCount)}})
	if e != nil {
		return nil, e
	}
	categories, e := catalog.Categories(r.DB)
	if e != nil {
		return nil, e
	}
	for _, item := range data["items"].([]core.M) {
		directoryLabel(item, item["repositoryFullName"].(string))
	}
	data["categories"] = categories[:min(10, len(categories))]
	data["reviews"] = reviews
	var number, count int
	var title, theme string
	e = r.DB.QueryRow(`SELECT issue_number,title,theme,(SELECT count(*) FROM featured_column_items i WHERE i.column_id=c.id) FROM featured_columns c WHERE status='published' ORDER BY published_at DESC,issue_number DESC LIMIT 1`).Scan(&number, &title, &theme, &count)
	if e == nil {
		data["featured"] = core.M{"number": number, "count": count, "title": title, "theme": theme}
	} else if !errors.Is(e, sql.ErrNoRows) {
		return nil, e
	}
	return data, nil
}
func directoryLabel(item core.M, repo string) {
	name, _ := item["displayName"].(string)
	if name == "" {
		name = repo
	}
	first, _ := utf8.DecodeRuneInString(name)
	item["initial"] = strings.ToUpper(string(first))
	item["tier"] = map[string]string{"standard": "已标测", "quick": "已快测", "none": "未测评", "unlabelled": "未标注档位"}[item["assessmentTier"].(string)]
	item["audit"] = map[any]string{true: "已安全审计", false: "未安全审计", nil: "安全审计未标注"}[item["securityAudit"]]
}
func directoryFeatured(db *sql.DB, items []core.M) error {
	if len(items) == 0 {
		return nil
	}
	ids := make([]any, len(items))
	byID := map[string]core.M{}
	for i, item := range items {
		id := item["pluginId"].(string)
		ids[i] = id
		byID[id] = item
	}
	rows, e := db.Query(`SELECT plugin_id,count(DISTINCT column_id) FROM featured_column_items i JOIN featured_columns c ON c.id=i.column_id WHERE c.status='published' AND i.plugin_id IN (?`+strings.Repeat(",?", len(items)-1)+`) GROUP BY plugin_id`, ids...)
	if e != nil {
		return e
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var n int
		if e = rows.Scan(&id, &n); e != nil {
			return e
		}
		byID[id]["featured"] = n
	}
	return rows.Err()
}
func directoryPlugin(r *core.Request) (any, error) {
	id := r.Param("pluginId")
	data, e := catalog.Detail(r.DB, id)
	if e != nil {
		return nil, e
	}
	directoryLabel(data, data["repository"].(core.M)["fullName"].(string))
	if e = directoryFeatured(r.DB, []core.M{data}); e != nil {
		return nil, e
	}
	data["reviews"], e = directoryReviews(r.DB, id, -1)
	if e != nil {
		return nil, e
	}
	var favorite bool
	if r.UserID != "" {
		e = r.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM plugin_favorites WHERE plugin_id=? AND user_id=?)`, id, r.UserID).Scan(&favorite)
	}
	data["user"], data["favorited"], data["folder"] = r.UserID, favorite, r.Query("from")
	return data, e
}

func directoryClip(s string, n int) string {
	v := []rune(strings.TrimSpace(s))
	return string(v[:min(n, len(v))])
}
func directoryHref(path string, values url.Values, key, value string) string {
	q := url.Values{}
	for k, v := range values {
		if k != "page" {
			q[k] = v
		}
	}
	if value == "" || key == "page" && value == "1" {
		q.Del(key)
	} else {
		q.Set(key, value)
	}
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}
func directoryPager(data core.M, path string, q url.Values, page, pages int) {
	params := map[string]string{}
	for k := range q {
		if k != "page" {
			params[k] = q.Get(k)
		}
	}
	data["params"] = params
	data["page"] = page
	data["total_pages"] = pages
	data["multiple"] = pages > 1
	data["outside"] = page > 1 && page > pages
	data["first"] = directoryHref(path, q, "page", "1")
	if page > 1 {
		data["prev"] = directoryHref(path, q, "page", strconv.Itoa(page-1))
	}
	if page < pages {
		data["next"] = directoryHref(path, q, "page", strconv.Itoa(page+1))
	}
}
func directoryPlugins(r *core.Request) (any, error) {
	q := url.Values{}
	for k, n := range map[string]int{"q": 100, "cat": 40, "tag": 64, "page": 18} {
		if s := directoryClip(r.Query(k), n); s != "" {
			q.Set(k, s)
		}
	}
	var groups []core.M
	for _, g := range []struct {
		key, title string
		options    [][2]string
	}{
		{"has_reviews", "评测", [][2]string{{"", "全部"}, {"yes", "已有评测"}, {"no", "暂无评测"}}},
		{"assessment", "档位", [][2]string{{"", "全部"}, {"quick", "已快测"}, {"standard", "已标测"}}},
		{"security", "安全", [][2]string{{"", "全部"}, {"yes", "已安全审计"}, {"no", "未安全审计"}}},
		{"sort", "排序", [][2]string{{"", "按资料更新时间"}, {"reviews", "按评测数"}, {"asc", "↑"}, {"desc", "↓"}}},
	} {
		var links []core.M
		for _, choice := range g.options {
			key, v := g.key, choice[0]
			if v == "asc" || v == "desc" {
				key = "dir"
				if v == "desc" {
					v = ""
				}
			}
			if v != "" && r.Query(key) == v {
				q.Set(key, v)
			}
			links = append(links, core.M{"key": key, "value": v, "text": choice[1]})
		}
		groups = append(groups, core.M{"name": g.title, "links": links})
	}
	if r.Query("assessment") == "security" {
		q.Set("security", "yes")
	}
	for _, g := range groups {
		for _, link := range g["links"].([]core.M) {
			k, v := link["key"].(string), link["value"].(string)
			link["href"] = directoryHref("/plugins", q, k, v)
			link["active"] = q.Get(k) == v
		}
	}
	data, e := catalog.List(r.DB, q)
	if e != nil {
		return nil, e
	}
	items := data["items"].([]core.M)
	for _, item := range items {
		directoryLabel(item, item["repositoryFullName"].(string))
	}
	if e = directoryFeatured(r.DB, items); e != nil {
		return nil, e
	}
	categories, e := catalog.Categories(r.DB)
	if e != nil {
		return nil, e
	}
	for _, c := range categories {
		slug := c["slug"].(string)
		c["active"] = slug == q.Get("cat")
		c["href"] = directoryHref("/plugins", q, "cat", slug)
	}
	data["groups"], data["categories"], data["all"] = groups, categories, directoryHref("/plugins", q, "cat", "")
	if data["total"] == 0 {
		var count int
		if e = r.DB.QueryRow(`SELECT count(*) FROM plugins`).Scan(&count); e != nil {
			return nil, e
		}
		data["unfiltered"] = count
	}
	directoryPager(data, "/plugins", q, data["page"].(int), data["total_pages"].(int))
	return data, nil
}
