package catalog

import (
	"database/sql"
	"fmt"
	"regexp"
	"review/internal/core"
	"strings"
)

var slugFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,31}$`)
var topicFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// Categories counts distinct repositories as well as packages. Hidden mappings
// don't classify a repo for public browsing.
func Categories(db *sql.DB) ([]M, error) {
	rows, err := query(db, `SELECT c.slug,c.label,c.sort_order AS sortOrder,COUNT(DISTINCT r.id) AS repositoryCount,COUNT(DISTINCT p.id) AS pluginCount
 FROM plugin_categories c JOIN repositories r ON EXISTS (SELECT 1 FROM json_each(c.topics) ct JOIN json_each(r.topics) rt ON ct.value=rt.value)
 JOIN plugins p ON p.repository_id=r.id WHERE c.is_visible=1 GROUP BY c.slug ORDER BY c.sort_order,c.slug`)
	if err != nil {
		return nil, err
	}
	var n, p int
	if err = db.QueryRow(`SELECT count(DISTINCT r.id),count(*) FROM repositories r JOIN plugins p ON p.repository_id=r.id WHERE NOT `+mapped+`)`).Scan(&n, &p); err != nil {
		return nil, err
	}
	if p > 0 {
		rows = append(rows, M{"slug": "__none__", "label": "未分类", "repositoryCount": n, "pluginCount": p, "sortOrder": 9999})
	}
	for _, m := range rows {
		m["isVisible"] = true
	}
	return rows, nil
}
func adminCategories(r *core.Request) (any, error) {
	rows, err := query(r.DB, `SELECT c.slug,c.label,c.topics,c.sort_order AS sortOrder,c.is_visible AS isVisible,c.updated_at AS updatedAt,
 COUNT(DISTINCT r.id) AS repositoryCount,COUNT(DISTINCT p.id) AS pluginCount FROM plugin_categories c
 LEFT JOIN repositories r ON EXISTS (SELECT 1 FROM json_each(c.topics) ct JOIN json_each(r.topics) rt ON ct.value=rt.value)
 LEFT JOIN plugins p ON p.repository_id=r.id GROUP BY c.slug ORDER BY c.sort_order,c.slug`)
	if err != nil {
		return nil, err
	}
	for _, m := range rows {
		m["isVisible"] = m["isVisible"] == int64(1)
		m["topics"] = decodeList(m["topics"])
	}
	topics, err := query(r.DB, `SELECT rt.value AS topic,COUNT(DISTINCT r.id) AS repositoryCount,
 EXISTS (SELECT 1 FROM plugin_categories c,json_each(c.topics) ct WHERE ct.value=rt.value) AS mapped
 FROM repositories r,json_each(r.topics) rt GROUP BY rt.value ORDER BY repositoryCount DESC,topic`)
	if err != nil {
		return nil, err
	}
	for _, m := range topics {
		m["mapped"] = m["mapped"] == int64(1)
	}
	return M{"categories": rows, "topics": topics}, nil
}
func checkSlug(s string) error {
	if s == "__none__" {
		return invalid("slug", "`__none__` 是未分类的保留值，不能用作分类标识。")
	}
	if !slugFormat.MatchString(s) {
		return invalid("slug", "分类标识需为 2–32 位小写字母/数字/连字符（会进 URL）。")
	}
	return nil
}
func saveCategory(r *core.Request) (any, error) {
	var b M
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	slug, label := strings.ToLower(text(b["slug"])), text(b["label"])
	if e := checkSlug(slug); e != nil {
		return nil, e
	}
	if label == "" || length(label) > 20 {
		return nil, invalid("label", "分类名称需为 1–20 个字符。")
	}
	raw, _ := b["topics"].([]any)
	topics := []string{}
	seen := map[string]bool{}
	for _, item := range raw {
		t := strings.ToLower(text(item))
		if !topicFormat.MatchString(t) {
			return nil, invalid("topics", "topic 不合法："+clip(t, 40))
		}
		if !seen[t] {
			topics = append(topics, t)
			seen[t] = true
		}
	}
	if len(topics) == 0 || len(topics) > 50 {
		return nil, invalid("topics", "一个分类需认领 1–50 个 topic。")
	}
	sort := 100
	if n, ok := b["sortOrder"].(float64); ok {
		if n != float64(int(n)) || n < 0 || n > 9999 {
			return nil, invalid("sortOrder", "排序值需为 0–9999 的整数。")
		}
		sort = int(n)
	}
	v, exists := b["isVisible"]
	visible := !exists || v == true
	now := core.Now()
	err := core.Transaction(r, func(tx *sql.Tx) error {
		var clash string
		e := tx.QueryRow("SELECT slug FROM plugin_categories WHERE label=? AND slug<>?", label, slug).Scan(&clash)
		if e == nil {
			return invalid("label", fmt.Sprintf("分类名称「%s」已被分类 %s 使用。", label, clash))
		}
		if e != sql.ErrNoRows {
			return e
		}
		_, e = tx.Exec(`INSERT INTO plugin_categories(slug,label,topics,sort_order,is_visible,created_at,updated_at) VALUES(?,?,?,?,?,?,?)
   ON CONFLICT(slug) DO UPDATE SET label=excluded.label,topics=excluded.topics,sort_order=excluded.sort_order,is_visible=excluded.is_visible,updated_at=excluded.updated_at`, slug, label, encode(topics), sort, visible, now, now)
		if e != nil {
			return e
		}
		return audit{action: "category.upsert", key: "category_upsert:" + slug + ":" + core.ID(), kind: "admin", user: r.UserID, target: "plugin_category", id: slug, reason: "维护用途分类：" + label,
			snapshot: M{"slug": slug, "label": label, "topics": topics, "sort_order": sort, "is_visible": visible}, changes: M{"label": label, "topics": topics, "is_visible": visible}}.record(tx)
	})
	if err != nil {
		return nil, err
	}
	return r.JSON(201, M{"category": M{"slug": slug, "label": label, "topics": topics, "sortOrder": sort, "isVisible": visible, "repositoryCount": 0, "pluginCount": 0, "updatedAt": now}})
}
func deleteCategory(r *core.Request) (any, error) {
	slug := strings.ToLower(text(r.Query("slug")))
	if e := checkSlug(slug); e != nil {
		return nil, e
	}
	var deleted bool
	err := core.Transaction(r, func(tx *sql.Tx) error {
		res, e := tx.Exec(`DELETE FROM plugin_categories WHERE slug=?`, slug)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		deleted = n > 0
		return audit{action: "category.delete", key: "category_delete:" + slug + ":" + core.ID(), kind: "admin", user: r.UserID, target: "plugin_category", id: slug, reason: "删除用途分类：" + slug, snapshot: M{"slug": slug}, changes: M{"deleted": deleted}}.record(tx)
	})
	if err != nil {
		return nil, err
	}
	if !deleted {
		return nil, missing("该分类不存在（可能已被删除）。")
	}
	return M{"deleted": true}, nil
}
