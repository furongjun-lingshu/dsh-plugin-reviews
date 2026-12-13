package site

import (
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"review/internal/catalog"
	"review/internal/core"
)

func init() { registerPages(reviewsPages) }
func reviewsPages(s *Site) {
	s.Page("/reviews", core.Public, "评测", "reviews-list", reviewsList)
	s.Page("/reviews/{reviewId}", core.Public, "评测", "reviews-detail", reviewsDetail)
	s.Page("/me/drafts/{draftId}", core.User, "编辑评测草稿", "reviews-editor", reviewsEditor)
	s.Page("/me/drafts/{draftId}/choose-plugin", core.User, "选择所对应的插件", "reviews-choose", reviewsChoose)
}

func reviewsText(s string, n int) string {
	v := []rune(strings.TrimSpace(strings.ReplaceAll(s, "\x00", "")))
	return string(v[:min(n, len(v))])
}
func reviewsPage(r *core.Request) int {
	p, e := strconv.ParseInt(strings.TrimSpace(r.Query("page")), 10, 32)
	if e != nil || p < 1 {
		return 1
	}
	return int(p)
}
func reviewsLink(path string, params url.Values, k, v string) string {
	next := url.Values{}
	for key, vals := range params {
		if key != k && key != "page" {
			next[key] = vals
		}
	}
	if v != "" && !(k == "page" && v == "1") {
		next.Set(k, v)
	}
	if len(next) == 0 {
		return path
	}
	return path + "?" + next.Encode()
}
func reviewsPager(out core.M, path string, params url.Values, page, count int) {
	out["path"], out["params"], out["page"], out["pages"] = path, params, page, count
	out["outside"] = page > 1 && page > count
	out["first"] = reviewsLink(path, params, "page", "1")
	if page > 1 {
		out["prev"] = reviewsLink(path, params, "page", strconv.Itoa(page-1))
	}
	if page < count {
		out["next"] = reviewsLink(path, params, "page", strconv.Itoa(page+1))
	}
}
func reviewsVersion(raw any) string {
	v, _ := raw.(core.M)
	if s, ok := raw.(string); ok {
		_ = json.Unmarshal([]byte(s), &v)
	}
	if x, ok := v["value"].(string); ok && v["kind"] == "known" && strings.TrimSpace(x) != "" {
		return x
	}
	return "未知"
}

// The generic review API does not expose search, category or cover fields.
// Match the same published revision (including review ownership) in both queries.
const reviewsCover = `(SELECT '/media/'||f.attachment_id||'/'||f.variant_key FROM review_revision_attachment_links a
 JOIN attachment_files f ON f.id=a.file_id WHERE a.review_revision_id=v.id AND a.usage='cover'
 AND f.processing_state='ready' AND f.variant_role='display' LIMIT 1)`

func reviewsList(r *core.Request) (any, error) {
	keyword := reviewsText(r.Query("q"), 100)
	if r.Query("tab") == "packs" {
		return reviewsPacks(r, keyword)
	}
	page := reviewsPage(r)
	cat := reviewsText(r.Query("cat"), 40)
	source := r.Query("source")
	if source != "site" && source != "community" {
		source = ""
	}
	params := url.Values{}
	for k, v := range map[string]string{"q": keyword, "cat": cat, "source": source} {
		if v != "" {
			params.Set(k, v)
		}
	}
	categories, e := catalog.Categories(r.DB)
	if e != nil {
		return nil, e
	}
	for _, c := range categories {
		c["href"] = reviewsLink("/reviews", params, "cat", c["slug"].(string))
	}
	var sources []core.M
	for _, s := range [][2]string{{"", "全部"}, {"site", "站点评测"}, {"community", "社区评测"}} {
		sources = append(sources, core.M{"active": s[0] == source, "label": s[1], "href": reviewsLink("/reviews", params, "source", s[0])})
	}
	out := core.M{"categories": categories, "sources": sources, "allCats": reviewsLink("/reviews", params, "cat", ""), "q": keyword, "cat": cat, "source": source, "filtered": len(params) > 0}
	from := ` FROM reviews r JOIN content_entities ce ON ce.id=r.id JOIN review_revisions v ON v.id=r.published_revision_id AND v.review_id=r.id
 JOIN users u ON u.id=ce.author_id LEFT JOIN plugins p ON p.id=r.plugin_id LEFT JOIN repositories repo ON repo.id=p.repository_id `
	where := ` WHERE ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL`
	order := ` ORDER BY ce.public_updated_at DESC,r.id`
	var args []any
	if utf8.RuneCountInString(keyword) >= 3 {
		from += ` JOIN review_search ON review_search.review_id=r.id`
		where += ` AND review_search MATCH ?`
		args = append(args, `"`+strings.ReplaceAll(keyword, `"`, `""`)+`"`)
		order = ` ORDER BY bm25(review_search,0,8,1,4),r.id`
	} else if keyword != "" {
		where += ` AND (instr(lower(v.title),lower(?)) OR instr(lower(v.body_markdown),lower(?)) OR instr(lower(coalesce(p.display_name,repo.full_name)),lower(?)))`
		args = append(args, keyword, keyword, keyword)
	}
	if source != "" {
		where += ` AND r.source_kind=?`
		args = append(args, source)
	}
	if cat != "" {
		const mapped = `EXISTS(SELECT 1 FROM plugin_categories c,json_each(c.topics) t WHERE c.is_visible=1 AND t.value IN (SELECT value FROM json_each(repo.topics))`
		if cat == "__none__" {
			where += " AND NOT " + mapped + ")"
		} else {
			where += " AND " + mapped + " AND c.slug=?)"
			args = append(args, cat)
		}
	}
	const size = 20
	var total int
	if e = r.DB.QueryRow(`SELECT count(*)`+from+where, args...).Scan(&total); e != nil {
		return nil, e
	}
	out["total"] = total
	reviewsPager(out, "/reviews", params, page, (total+size-1)/size)
	if total == 0 || out["outside"] == true {
		return out, nil
	}
	rows, e := r.DB.Query(`SELECT r.id,v.title,r.source_kind,ce.public_updated_at,u.nickname,r.plugin_id,coalesce(p.display_name,repo.full_name),p.plugin_path,v.plugin_version,`+reviewsCover+from+where+order+` LIMIT ? OFFSET ?`, append(args, size, int64(page-1)*size)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var items []core.M
	for rows.Next() {
		var id, title, source, version string
		var author, pid, label, path, cover sql.NullString
		var updated any
		if e = rows.Scan(&id, &title, &source, &updated, &author, &pid, &label, &path, &version, &cover); e != nil {
			return nil, e
		}
		name := label.String
		if path.String != "" && path.String != "." {
			name += " / " + path.String
		}
		full := reviewsVersion(version)
		short, _, _ := strings.Cut(full, "(")
		if short = strings.TrimSpace(short); short == "" {
			short = full
		}
		items = append(items, core.M{"id": id, "title": title, "source": source, "updated": updated, "author": author.String, "plugin": pid.String, "name": name, "version": full, "short": short, "cover": cover.String})
	}
	out["items"] = items
	return out, rows.Err()
}

func reviewsPacks(r *core.Request, q string) (any, error) {
	// Both the pack release and its review must still be public.
	rows, e := r.DB.Query(`SELECT pr.id,v.title,l.pack_id,l.title,l.release_number,coalesce(u.nickname,rc.author_id),v.submitted_at
 FROM pack_reviews pr JOIN plugin_pack_releases l ON l.id=pr.release_id JOIN content_entities ce ON ce.id=l.id
 JOIN pack_review_revisions v ON v.id=pr.published_revision_id AND v.review_id=pr.id AND v.release_id=l.id
 JOIN content_entities rc ON rc.id=pr.id JOIN users u ON u.id=rc.author_id
 WHERE rc.withdrawn_at IS NULL AND rc.hidden_at IS NULL AND l.release_number IS NOT NULL AND l.review_status='published'
 AND ce.withdrawn_at IS NULL AND ce.hidden_at IS NULL AND instr(lower(v.title),lower(?))>0 ORDER BY v.submitted_at DESC,pr.id DESC`, q)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var items []core.M
	for rows.Next() {
		var id, title, pack, name, author string
		var number, at int64
		if e = rows.Scan(&id, &title, &pack, &name, &number, &author, &at); e != nil {
			return nil, e
		}
		items = append(items, core.M{"id": id, "title": title, "packId": pack, "packTitle": name, "releaseNumber": number, "author": author, "created": at})
	}
	return core.M{"packs": true, "items": items, "total": len(items), "q": q}, rows.Err()
}

var reviewsLevels = [][2]string{{"quick", "快测"}, {"standard", "标准测评"}, {"deep", "深度审计"}, {"security", "仅安全审计"}}
var reviewsVerdicts = [][2]string{{"helpful", "真有用"}, {"harmful", "帮倒忙"}, {"no-difference", "没啥差别"}, {"undetermined", "还说不准"}, {"untestable", "没法测"}}

func reviewsLabel(options [][2]string, key any) string {
	for _, o := range options {
		if o[0] == key {
			return o[1]
		}
	}
	return ""
}
func reviewsEvidence(raw any) []core.M {
	if s, ok := raw.(string); ok {
		if json.Unmarshal([]byte(s), &raw) != nil {
			return nil
		}
	}
	refs, _ := raw.([]any)
	var result []core.M
	for _, v := range refs {
		m, _ := v.(core.M)
		link, _ := m["url"].(string)
		u, e := url.Parse(link)
		if e == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" {
			result = append(result, m)
		}
	}
	return result
}
func reviewsHero(seed string) core.M {
	r := func(salt uint32) float64 {
		h := uint32(2166136261) ^ salt
		for _, ch := range seed {
			h = (h ^ uint32(ch)) * 16777619
		}
		return float64(h%10000) / 10000
	}
	radius := 60 + math.Round(r(6)*70)
	x := 280 * (.55 + r(7)*.35)
	return core.M{"angle": 12 + math.Round(r(1)*48), "glowX": .15 + r(2)*.7, "glowY": .1 + r(3)*.6, "cx": 1200 * (.62 + r(4)*.3), "cy": 260 * (.2 + r(5)*.5), "r": radius, "outer": radius * 1.7, "edge": radius * 2.5, "x": x}
}
func reviewsDetail(r *core.Request) (any, error) {
	id := r.Param("reviewId")
	var author string
	var hidden, withdrawn, pack, published bool
	var version int64
	var first, updated any
	var level, cover sql.NullString
	e := r.DB.QueryRow(`SELECT ce.author_id,ce.visibility_control_version,ce.hidden_at IS NOT NULL,ce.withdrawn_at IS NOT NULL,
 ce.first_published_at,ce.public_updated_at,pr.id IS NOT NULL,v.id IS NOT NULL,v.assessment_level,`+reviewsCover+`
 FROM reviews r JOIN content_entities ce ON ce.id=r.id LEFT JOIN review_revisions v ON v.id=r.published_revision_id AND v.review_id=r.id
 LEFT JOIN pack_reviews pr ON pr.id=r.id WHERE r.id=?`, id).Scan(&author, &version, &hidden, &withdrawn, &first, &updated, &pack, &published, &level, &cover)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, core.Missing()
	}
	if e != nil {
		return nil, e
	}
	out := core.M{"reviewId": id, "user": r.UserID, "isAuthor": r.UserID != "" && author == r.UserID, "admin": r.Role == "admin", "version": version, "hidden": hidden, "withdrawn": withdrawn, "pack": pack}
	if hidden || withdrawn || (!pack && !published) {
		out["unavailable"] = true
		return out, nil
	}
	path := "/api/reviews/" + url.PathEscape(id)
	if pack {
		path = "/api/pack-reviews/" + url.PathEscape(id)
	}
	item, e := api(r, path)
	if e != nil {
		return nil, e
	}
	if !pack {
		item["assessmentLevel"] = level.String
		item["cover"] = cover.String
		item["first"] = first
		item["updated"] = updated
		item["pluginLabel"] = reviewsVersion(item["pluginVersion"])
		out["vote"], e = api(r, path+"/helpful")
		if e != nil {
			return nil, e
		}
		history, e := api(r, path+"/revisions")
		if e != nil {
			return nil, e
		}
		revisions, _ := history["revisions"].([]any)
		for _, v := range revisions {
			rev, _ := v.(core.M)
			stamp, _ := rev["submittedAt"].(string)
			if t, err := time.Parse(time.RFC3339, stamp); err == nil {
				rev["ms"] = t.UnixMilli()
			}
		}
		out["history"] = history
	}
	item["dshLabel"] = reviewsVersion(item["dshVersion"])
	item["level"] = reviewsLabel(reviewsLevels, item["assessmentLevel"])
	item["judgment"] = reviewsLabel(reviewsVerdicts, item["verdict"])
	item["refs"] = reviewsEvidence(item["evidenceRefs"])
	switch item["verdict"] {
	case "helpful", "harmful", "no-difference":
		item["conclusive"] = true
	}
	out["item"], out["hero"] = item, reviewsHero(id)
	comments, e := api(r, "/api/content/"+url.PathEscape(id)+"/comments")
	if e != nil {
		return nil, e
	}
	out["discussion"] = core.M{"contentId": id, "user": r.UserID, "comments": comments}
	return out, nil
}
