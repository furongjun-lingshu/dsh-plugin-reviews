package site

import (
	"database/sql"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"review/internal/catalog"
	"review/internal/core"
)

func reviewsDraft(r *core.Request) (core.M, error) {
	data, e := api(r, "/api/drafts?draftId="+url.QueryEscape(r.Param("draftId")))
	var domain *core.Error
	if errors.As(e, &domain) && (domain.Status == 403 || domain.Status == 400) {
		return nil, core.Missing()
	}
	return data, e
}
func reviewsChoose(r *core.Request) (any, error) {
	draft, e := reviewsDraft(r)
	if e != nil {
		return nil, e
	}
	q, page := reviewsText(r.Query("q"), 100), reviewsPage(r)
	result, e := catalog.List(r.DB, url.Values{"q": {q}, "page": {strconv.Itoa(page)}, "page_size": {"10"}})
	if e != nil {
		return nil, e
	}
	params := url.Values{}
	if q != "" {
		params.Set("q", q)
	}
	reviewsPager(result, "/me/drafts/"+url.PathEscape(r.Param("draftId"))+"/choose-plugin", params, page, result["total_pages"].(int))
	result["draft"], result["q"] = draft, q
	return result, nil
}
func reviewsEditor(r *core.Request) (any, error) {
	draft, e := reviewsDraft(r)
	if e != nil {
		return nil, e
	}
	prefs, e := api(r, "/api/me/preferences")
	if e != nil {
		return nil, e
	}
	var cover sql.NullString
	var limit int
	e = r.DB.QueryRow(`SELECT (SELECT '/media/'||f.attachment_id||'/'||f.variant_key FROM draft_attachment_links l JOIN attachment_files f ON f.id=l.file_id
 WHERE l.draft_id=? AND l.usage='cover' AND f.processing_state='ready' AND f.variant_role='display' LIMIT 1),
 coalesce((SELECT cast(value AS INTEGER) FROM site_settings WHERE key='imports.max_markdown_bytes'),524288)`, draft["draftId"]).Scan(&cover, &limit)
	if e != nil {
		return nil, e
	}
	draft["cover"], draft["limit"], draft["autosave"] = cover.String, limit, prefs["editorAutosaveSeconds"]
	draft["levels"], draft["verdicts"] = reviewsLevels, reviewsVerdicts
	payload, ok := draft["payload"].(core.M)
	if !ok {
		return nil, core.Invalid("草稿内容格式不正确。")
	}
	var body, evidence []string
	segments, _ := payload["body"].([]any)
	for _, part := range segments {
		seg, _ := part.(core.M)
		text, _ := seg["markdown"].(string)
		body = append(body, text)
	}
	refs, _ := payload["evidence"].([]any)
	for _, part := range refs {
		ref, _ := part.(core.M)
		link, _ := ref["url"].(string)
		if note, _ := ref["note"].(string); note != "" {
			link += " | " + note
		}
		evidence = append(evidence, link)
	}
	draft["body"], draft["evidence"] = strings.Join(body, "\n\n"), strings.Join(evidence, "\n")
	return draft, nil
}
