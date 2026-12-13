package site

import (
	"database/sql"
	"errors"
	"net/url"
	"strconv"

	"review/internal/core"
)

func directoryPacks(r *core.Request) (any, error) {
	q := url.Values{}
	if text := directoryClip(r.Query("q"), 100); text != "" {
		q.Set("q", text)
	}
	q.Set("page", r.Query("page"))
	data, e := api(r, "/api/packs?"+q.Encode())
	if e != nil {
		return nil, e
	}
	directoryPager(data, "/packs", q, int(data["page"].(float64)), int(data["total_pages"].(float64)))
	return data, nil
}
func directoryPackView(r *core.Request) (any, error) {
	v, _ := strconv.ParseInt(r.Query("v"), 10, 64)
	data, e := api(r, "/api/packs/"+url.PathEscape(r.Param("packId"))+"?v="+strconv.FormatInt(v, 10))
	if e != nil {
		return nil, e
	}
	data["user"], data["version"] = r.UserID, v
	return data, nil
}
func directoryPack(r *core.Request) (any, error) {
	raw, e := directoryPackView(r)
	if e != nil {
		return nil, e
	}
	data := raw.(core.M)
	release, ok := data["selected"].(core.M)
	if !ok {
		return data, nil
	}
	id := release["releaseId"].(string)
	if data["requestedUnavailable"] != true {
		data["contentId"] = id
		data["comments"], e = api(r, "/api/content/"+url.PathEscape(id)+"/comments")
		if e != nil {
			return nil, e
		}
	}
	seconds, e := directorySetting(r.DB, "catalog.install_check_validity_seconds", 86400, 3600, 30*86400)
	if e != nil {
		return nil, e
	}
	// Only the latest check for each item is relevant. Never claim a stale check is current.
	rows, e := r.DB.Query(`SELECT i.position,c.state,coalesce(c.detail,'目标不存在'),coalesce(c.completed_at,0) FROM plugin_pack_release_items i JOIN plugin_install_checks c ON c.id=(SELECT id FROM plugin_install_checks WHERE release_item_id=i.id ORDER BY check_sequence DESC LIMIT 1) WHERE i.release_id=?`, id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	checks := map[int]string{}
	cutoff := core.Now() - int64(seconds)*1000
	for rows.Next() {
		var position int
		var state, detail string
		var done int64
		if e = rows.Scan(&position, &state, &detail, &done); e != nil {
			return nil, e
		}
		switch state {
		case "ok":
			checks[position] = "已核验通过"
			if done < cutoff {
				checks[position] = "待复查（核验已过期）"
			}
		case "failed":
			checks[position] = "核验未通过（" + detail + "）"
		case "pending":
			checks[position] = "核验中"
		default:
			checks[position] = "待核实（缺少安装目标）"
		}
	}
	for _, raw := range release["items"].([]any) {
		item := raw.(core.M)
		n := int(item["position"].(float64))
		item["number"], item["check"] = n+1, checks[n]
	}
	return data, rows.Err()
}
func directoryOwned(r *core.Request, id string) (core.M, error) {
	var author string
	e := r.DB.QueryRow(`SELECT p.author_id FROM plugin_pack_releases l JOIN plugin_packs p ON p.id=l.pack_id WHERE l.id=?`, id).Scan(&author)
	if errors.Is(e, sql.ErrNoRows) || e == nil && author != r.UserID {
		return nil, core.Missing()
	}
	if e != nil {
		return nil, e
	}
	return api(r, "/api/pack-releases/"+url.PathEscape(id))
}
func directoryNew(r *core.Request) (any, error) {
	data, e := api(r, "/api/me/favorites?kind=plugin")
	if e != nil {
		return nil, e
	}
	if id := r.Query("from"); id != "" {
		prior, e := directoryOwned(r, id)
		if e != nil {
			return nil, e
		}
		if prior["reviewStatus"] != "published" {
			return nil, core.Missing()
		}
		data["prior"] = prior
		// Do not send two editors for a plugin present in both the snapshot and favorites.
		included := map[any]bool{}
		for _, item := range prior["items"].([]any) {
			included[item.(core.M)["pluginId"]] = true
		}
		var extra []core.M
		for _, raw := range data["plugins"].([]any) {
			item := raw.(core.M)
			if !included[item["pluginId"]] {
				extra = append(extra, item)
			}
		}
		data["plugins"] = extra
	}
	return data, nil
}
func directoryEdit(r *core.Request) (any, error) {
	release, e := directoryOwned(r, r.Param("releaseId"))
	if e != nil {
		return nil, e
	}
	data := core.M{"prior": release, "editable": release["reviewStatus"] == "draft" || release["reviewStatus"] == "rejected"}
	if data["editable"] == true {
		prefs, e := api(r, "/api/me/preferences")
		if e != nil {
			return nil, e
		}
		data["autosave"] = prefs["editorAutosaveSeconds"]
	}
	return data, nil
}
