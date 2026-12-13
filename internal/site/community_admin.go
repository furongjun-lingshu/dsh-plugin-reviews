package site

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"net/url"
	"slices"
	"strings"
	"time"

	"review/internal/core"
)

var communityStages = []communityOption{{"pending", "等待检查"}, {"checking", "检查中"}, {"needs_changes", "需要修改"}, {"manual_review", "等待人工审核"}, {"approved", "已通过"}, {"published", "已发布"}, {"ineligible", "不符合条件"}}

func communityAdmin(r *core.Request) (any, error) {
	state := r.Query("state")
	stages := []string{state}
	if communityLabel(communityStages, state) == "" {
		state = ""
		stages = []string{"manual_review", "pending", "needs_changes"}
	}
	data := core.M{"state": state, "stages": communityStages, "me": r.UserID}
	var items []core.M
	for _, k := range stages {
		d, e := api(r, "/api/admin/submissions?state="+k)
		if e != nil {
			return nil, e
		}
		for _, raw := range d["items"].([]any) {
			row := raw.(core.M)
			row["label"] = communityLabel(communityStages, k)
			t, _ := time.Parse(time.RFC3339, row["submittedAt"].(string))
			row["ms"] = t.UnixMilli()
			items = append(items, row)
		}
	}
	slices.SortStableFunc(items, func(a, b core.M) int {
		order := cmp.Or(cmp.Compare(a["ms"].(int64), b["ms"].(int64)), cmp.Compare(a["submissionId"].(string), b["submissionId"].(string)))
		if state != "" {
			return -order
		}
		return order
	})
	data["submissions"] = items
	// Counts only: the full records are rendered on each queue's own page.
	var packs, claims, roles int
	if err := r.DB.QueryRow(`SELECT (SELECT count(*) FROM plugin_pack_releases WHERE review_status='pending'),
 (SELECT count(*) FROM plugin_ownerships WHERE status='pending'),(SELECT count(*) FROM role_applications WHERE status='pending')`).Scan(&packs, &claims, &roles); err != nil {
		return nil, err
	}
	data["links"] = []struct {
		URL, Title, Intro, Link string
		Count                   int
	}{
		{"/admin/featured", "精选专栏", "按期编辑主题、前言、插件清单、评分和测试集链接。", "前往精选专栏管理", -1},
		{"/admin/feedback", "问题反馈", "查看用户私下提交的站点问题，并通过站内通知回复。", "前往反馈队列", -1},
		{"/admin/imports", "插件清单导入", "粘贴仓库链接或 CSV，先预演，再分轮执行收录检查。", "前往插件清单导入", -1},
		{"/admin/operations", "操作记录", "按操作类型或操作人查询记录，查看审核决定。", "前往操作记录", -1},
		{"/admin/packs", "整合包审核", "核对整合包版本的外部链接与安装资料。", "前往整合包审核", packs},
		{"/admin/forum", "讨论区", "审核分区申请。通过后申请人会成为区长。", "前往分区申请审核", -1},
		{"/admin/plugins/ownerships", "插件认领审核", "确认无法自动匹配的插件归属。", "前往插件认领审核", claims},
		{"/admin/roles", "身份申请审核", "核对测评员、开发者的申请资格。", "前往身份申请审核", roles},
	}
	reports := []communityOption{{"open", "待处理"}, {"resolved", "已处理"}, {"dismissed", "已驳回"}, {"all", "全部"}}
	corrections := []communityOption{{"open", "待处理"}, {"accepted", "已采纳"}, {"rejected", "已拒绝"}, {"all", "全部"}}
	for _, group := range []struct {
		key     string
		options []communityOption
	}{{"reports", reports}, {"corrections", corrections}} {
		value := r.Query(group.key)
		if communityLabel(group.options, value) == "" {
			value = "open"
		}
		data[group.key+"State"] = value
		data[group.key+"Options"] = group.options
	}
	for _, panel := range [][2]string{{"appeals", "pack-appeals"}, {"health", "health?worker=1"}, {"discovery", "discovery"}, {"settings", "settings"}, {"reports", "reports?state=" + data["reportsState"].(string)}, {"corrections", "corrections?state=" + data["correctionsState"].(string)}, {"categories", "categories"}, {"backups", "backups"}, {"users", "users"}} {
		// A failing diagnostics panel should not make other admin tasks unavailable.
		d, e := api(r, "/api/admin/"+panel[1])
		if e != nil {
			continue
		}
		data[panel[0]] = d
	}
	return data, nil
}

func communityOperations(r *core.Request) (any, error) {
	d, e := communityList(r, "action", "actor", "view")
	if e != nil {
		return nil, e
	}
	d["decisions"] = r.Query("view") == "decisions"
	d["action"] = r.Query("action")
	d["actor"] = r.Query("actor")
	prefix := map[string]string{"plugin": "/plugins/", "featured_column": "/featured/", "feedback_ticket": "/admin/feedback/"}
	var targets []string
	var linked []core.M
	for _, raw := range d["items"].([]any) {
		row := raw.(core.M)
		id, _ := row["target_id"].(string)
		kind, _ := row["target_type"].(string)
		if base := prefix[kind]; base != "" {
			row["href"] = base + url.PathEscape(id)
		} else if kind == "content_entity" || kind == "pack_release" || kind == "import_batch" {
			targets = append(targets, id)
			linked = append(linked, row)
		}
		row["stageLabel"] = communityLabel(communityStages, row["processing_state"])
	}
	if len(targets) == 0 {
		return d, nil
	}
	ids, err := json.Marshal(targets)
	if err != nil {
		return nil, err
	}
	rows, err := r.DB.Query(`WITH ids AS (SELECT value FROM json_each(?))
	 SELECT c.id, CASE WHEN c.content_type='pack_release' THEN '/packs/'||rel.pack_id||coalesce('?v='||rel.release_number,'') ELSE '/reviews/'||c.id END
	 FROM content_entities c LEFT JOIN plugin_pack_releases rel ON rel.id=c.id WHERE c.id IN ids
	 UNION ALL SELECT id,'/admin/imports/'||id FROM batch_jobs WHERE id IN ids AND batch_type='plugin_import'`, string(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	links := map[string]string{}
	for rows.Next() {
		var id string
		var href sql.NullString
		if err = rows.Scan(&id, &href); err != nil {
			return nil, err
		}
		links[id] = href.String
	}
	for i, row := range linked {
		row["href"] = links[targets[i]]
	}
	return d, rows.Err()
}

// Import reads have no JSON endpoint. Scope both reads to plugin_import so an
// author draft batch ID can never expose the private source files here.
func communityImports(r *core.Request) (any, error) {
	rows, e := r.DB.Query(`SELECT b.id,b.mode,b.created_at,u.nickname,count(i.id),count(i.id) FILTER(WHERE i.processing_state='pending'),count(i.id) FILTER(WHERE i.processing_state='failed') FROM batch_jobs b JOIN users u ON u.id=b.requested_by LEFT JOIN batch_job_items i ON i.batch_id=b.id WHERE b.batch_type='plugin_import' GROUP BY b.id ORDER BY b.created_at DESC,b.id DESC LIMIT 50`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	type batch struct {
		ID, Mode, Name         string
		At                     int64
		Total, Pending, Failed int
	}
	var batches []batch
	for rows.Next() {
		var b batch
		if e = rows.Scan(&b.ID, &b.Mode, &b.At, &b.Name, &b.Total, &b.Pending, &b.Failed); e != nil {
			return nil, e
		}
		batches = append(batches, b)
	}
	return batches, rows.Err()
}
func communityBatch(r *core.Request) (any, error) {
	id := r.Param("batchId")
	var mode, manifest, name string
	var at int64
	e := r.DB.QueryRow(`SELECT b.mode,b.created_at,b.input_manifest,u.nickname FROM batch_jobs b JOIN users u ON u.id=b.requested_by WHERE b.id=? AND b.batch_type='plugin_import'`, id).Scan(&mode, &at, &manifest, &name)
	if e == sql.ErrNoRows {
		return nil, core.Missing()
	}
	if e != nil {
		return nil, e
	}
	var info core.M
	if e = json.Unmarshal([]byte(manifest), &info); e != nil {
		return nil, e
	}
	rows, e := r.DB.Query(`SELECT id,processing_state,input_metadata,issues,coalesce(plugin_id,'') FROM batch_job_items WHERE batch_id=? ORDER BY position,id`, id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var items []core.M
	totals := map[string]int{}
	for rows.Next() {
		var itemID, state, meta, issues, plugin string
		if e = rows.Scan(&itemID, &state, &meta, &issues, &plugin); e != nil {
			return nil, e
		}
		var item core.M
		var messages []string
		if e = json.Unmarshal([]byte(meta), &item); e != nil {
			return nil, e
		}
		if e = json.Unmarshal([]byte(issues), &messages); e != nil {
			return nil, e
		}
		item["id"] = itemID
		item["state"] = state
		item["plugin"] = plugin
		item["message"] = strings.Join(messages, "；")
		totals[state]++
		items = append(items, item)
	}
	return core.M{"id": id, "mode": mode, "createdAt": at, "name": name, "info": info, "totals": totals, "items": items}, rows.Err()
}
