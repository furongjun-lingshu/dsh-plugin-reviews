package catalog

import (
	"database/sql"
	"net/url"
	"regexp"
	"review/internal/core"
	"strconv"
	"strings"
)

// The aggregate is shared by badges, filtering and ordering. A withdrawn,
// hidden, draft or mismatched revision must not leak into any of them.
const directory = `WITH stats AS (
 SELECT v.plugin_id,COUNT(*) AS reviews,COUNT(rv.assessment_level) AS assessed,
 MAX(CASE rv.assessment_level WHEN 'standard' THEN 2 WHEN 'deep' THEN 2 WHEN 'quick' THEN 1 ELSE 0 END) AS tier,
 COUNT(*) FILTER(WHERE rv.assessment_level IN ('deep','security')) AS audits
 FROM reviews v JOIN review_revisions rv ON rv.id=v.published_revision_id AND rv.review_id=v.id
 JOIN content_entities ce ON ce.id=v.id WHERE ce.hidden_at IS NULL AND ce.withdrawn_at IS NULL GROUP BY v.plugin_id
), matched AS (
 SELECT p.id AS pluginId,p.plugin_path AS pluginPath,p.created_at AS createdAt,p.updated_at AS updatedAt,
 COALESCE(n.value,p.display_name) AS displayName,COALESCE(d.value,p.description,r.description) AS description,
 p.author_login AS authorLogin,p.manifest_version AS manifestVersion,p.info_updated_at AS infoUpdatedAt,
 r.id AS repositoryId,r.github_repository_id AS githubRepositoryId,r.full_name AS repositoryFullName,
 r.html_url AS repositoryHtmlUrl,r.is_archived AS isArchived,r.availability_state AS availabilityState,
 r.last_checked_at AS lastCheckedAt,r.last_successful_check_at AS lastSuccessfulCheckAt,
 r.owner_login AS ownerLogin,r.owner_avatar_url AS ownerAvatarUrl,r.repo_updated_at AS repoUpdatedAt,r.topics,
 coalesce(s.reviews,0) AS publicReviewCount,
 CASE WHEN s.reviews IS NULL THEN 'none' WHEN s.assessed=0 THEN 'unlabelled' WHEN s.tier=2 THEN 'standard' WHEN s.tier=1 THEN 'quick' ELSE 'none' END AS assessmentTier,
 CASE WHEN s.audits>0 THEN 1 WHEN s.assessed<s.reviews THEN NULL ELSE 0 END AS securityAudit
 FROM plugins p JOIN repositories r ON r.id=p.repository_id LEFT JOIN stats s ON s.plugin_id=p.id
 LEFT JOIN plugin_field_overrides n ON n.plugin_id=p.id AND n.field_key='display_name'
 LEFT JOIN plugin_field_overrides d ON d.plugin_id=p.id AND d.field_key='description' WHERE 1=1 `
const mapped = `EXISTS (SELECT 1 FROM plugin_categories c,json_each(c.topics) ct WHERE c.is_visible=1 AND ct.value IN (SELECT value FROM json_each(r.topics))`

// attachCategories resolves visible category labels in Go memory instead of
// running a correlated json_each subquery per row in SQLite.
func attachCategories(db *sql.DB, items []M) error {
	if len(items) == 0 {
		return nil
	}
	rows, err := db.Query(`SELECT label,coalesce(topics,'[]') FROM plugin_categories WHERE is_visible=1 ORDER BY sort_order,slug`)
	if err != nil {
		return err
	}
	type catDef struct {
		label  string
		topics map[string]struct{}
	}
	var cats []catDef
	for rows.Next() {
		var label, raw string
		if err = rows.Scan(&label, &raw); err != nil {
			rows.Close()
			return err
		}
		set := map[string]struct{}{}
		for _, t := range decodeList(raw) {
			set[t] = struct{}{}
		}
		cats = append(cats, catDef{label: label, topics: set})
	}
	if err = rows.Close(); err != nil {
		return err
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, item := range items {
		topics, _ := item["topics"].([]string)
		labels := []string{}
		if len(topics) > 0 && len(cats) > 0 {
			for _, c := range cats {
				for _, t := range topics {
					if _, ok := c.topics[t]; ok {
						labels = append(labels, c.label)
						break
					}
				}
			}
		}
		item["categories"] = labels
	}
	return nil
}

func formatPlugin(m M, detail bool) {
	m["topics"] = decodeList(m["topics"])
	if _, ok := m["categories"].([]string); !ok {
		m["categories"] = decodeList(m["categories"])
	}
	m["isArchived"] = m["isArchived"] == int64(1)
	if m["securityAudit"] != nil {
		m["securityAudit"] = m["securityAudit"] == int64(1)
	}
	fields := []string{"repositoryId", "githubRepositoryId", "lastCheckedAt", "lastSuccessfulCheckAt"}
	if detail {
		repo := M{"htmlUrl": m["repositoryHtmlUrl"], "fullName": m["repositoryFullName"], "availabilityState": m["availabilityState"], "isArchived": m["isArchived"]}
		for _, k := range fields {
			repo[k] = m[k]
		}
		m["repository"] = repo
		fields = append(fields, "repositoryHtmlUrl", "repositoryFullName", "isArchived", "availabilityState", "publicReviewCount")
	} else {
		fields = append(fields, "createdAt")
	}
	for _, k := range fields {
		delete(m, k)
	}
}

// Detail returns the public plugin DTO, including its nested source repository.
func Detail(db *sql.DB, pluginID string) (M, error) {
	rows, err := query(db, directory+` AND p.id=?) SELECT x.* FROM matched x`, pluginID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, missing("该插件不存在或不可访问。")
	}
	formatPlugin(rows[0], true)
	if err = attachCategories(db, rows[:1]); err != nil {
		return nil, err
	}
	return rows[0], nil
}

var integerPrefix = regexp.MustCompile(`^[+-]?\d+`)

func parseInt(s string, fallback int) int {
	prefix := integerPrefix.FindString(strings.TrimSpace(s))
	if prefix == "" {
		return fallback
	}
	i, _ := strconv.Atoi(prefix)
	if i == 0 {
		return fallback
	}
	return i
}
func listHTTP(r *core.Request) (any, error) {
	q := r.R.URL.Query()
	page, size := 1, 20
	if q.Has("page") {
		page, _ = strconv.Atoi(strings.TrimSpace(q.Get("page")))
	}
	if page < 1 {
		return nil, invalid("page", "页码必须是从 1 开始的正整数。")
	}
	if q.Has("page_size") {
		size, _ = strconv.Atoi(strings.TrimSpace(q.Get("page_size")))
	}
	if size != 10 && size != 20 && size != 50 {
		return nil, invalid("page_size", "每页条数只允许 10、20、50。")
	}
	return browse(r.DB, q, page, size)
}

// List uses page defaults (12 cards) and accepts the original cat/has_reviews URL keys.
func List(db *sql.DB, q url.Values) (M, error) {
	return browse(db, q, max(1, parseInt(q.Get("page"), 1)), min(50, max(1, parseInt(q.Get("page_size"), 12))))
}
func browse(db *sql.DB, q url.Values, page, size int) (M, error) {
	where, order := "", ""
	args := []any{}
	keyword := clip(text(q.Get("q")), 100)
	if keyword != "" {
		pattern := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(keyword) + "%"
		where += ` AND (p.display_name LIKE ? ESCAPE '\' OR r.full_name LIKE ? ESCAPE '\' OR coalesce(p.description,r.description) LIKE ? ESCAPE '\')`
		args = append(args, pattern, pattern, pattern)
	}
	if tag := clip(q.Get("tag"), 64); tag == "__none__" {
		where += ` AND r.topics IS NULL`
	} else if tag != "" {
		where += ` AND EXISTS (SELECT 1 FROM json_each(r.topics) WHERE value=?)`
		args = append(args, tag)
	}
	cat := q.Get("cat")
	if cat == "" {
		cat = q.Get("category")
	}
	cat = clip(text(cat), 40)
	if cat == "__none__" {
		where += " AND NOT " + mapped + ")"
	} else if cat != "" {
		where += " AND " + mapped + " AND c.slug=?)"
		args = append(args, cat)
	}
	reviews := q.Get("has_reviews")
	if reviews == "" {
		reviews = q.Get("hasReviews")
	}
	where += map[string]string{"yes": " AND s.reviews>0", "no": " AND s.reviews IS NULL"}[reviews]
	security := q.Get("security")
	switch q.Get("assessment") {
	case "quick":
		where += " AND s.tier=1"
	case "standard":
		where += " AND s.tier=2"
	case "security":
		security = "yes"
	}
	where += map[string]string{"yes": " AND s.audits>0", "no": " AND coalesce(s.audits,0)=0"}[security]
	if keyword != "" {
		order = `CASE WHEN lower(displayName)=? THEN 0 WHEN instr(lower(displayName),?)=1 THEN 1 WHEN instr(lower(repositoryFullName),?)=1 THEN 2 ELSE 3 END, `
		k := strings.ToLower(keyword)
		args = append(args, k, k, k)
	}
	if q.Get("sort") == "reviews" {
		order += "publicReviewCount"
	} else {
		order += "updatedAt"
	}
	if q.Get("dir") == "asc" {
		order += " ASC"
	} else {
		order += " DESC"
	}
	order += ",pluginId ASC"
	// One statement gives the page and its count from the same snapshot, even
	// when the offset is beyond the final page.
	offset := min(page-1, int(^uint(0)>>1)/size) * size
	rows, err := query(db, directory+where+`), ranked AS (SELECT *,row_number() OVER(ORDER BY `+order+`) AS position FROM matched)
 SELECT totals.total,x.* FROM (SELECT count(*) AS total FROM matched) totals LEFT JOIN (SELECT * FROM ranked ORDER BY position LIMIT ? OFFSET ?) x ON 1 ORDER BY x.position`, append(args, size, offset)...)
	if err != nil {
		return nil, err
	}
	total := int(rows[0]["total"].(int64))
	items := []M{}
	for _, m := range rows {
		if m["pluginId"] == nil {
			continue
		}
		delete(m, "total")
		delete(m, "position")
		formatPlugin(m, false)
		items = append(items, m)
	}
	if err = attachCategories(db, items); err != nil {
		return nil, err
	}
	pages := (total + size - 1) / size
	return M{"items": items, "page": page, "page_size": size, "total": total, "total_pages": pages, "has_previous": page > 1, "has_next": page < pages}, nil
}
func search(r *core.Request) (any, error) {
	result, err := browse(r.DB, url.Values{"q": {r.Query("q")}}, 1, max(1, min(20, parseInt(r.Query("limit"), 10))))
	if err != nil {
		return nil, err
	}
	items := []M{}
	for _, m := range result["items"].([]M) {
		item := M{}
		for _, k := range []string{"pluginId", "displayName", "pluginPath", "repositoryFullName", "ownerAvatarUrl"} {
			item[k] = m[k]
		}
		items = append(items, item)
	}
	return M{"items": items}, nil
}
