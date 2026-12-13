package site

import (
	"net/url"
	"review/internal/core"
	"strconv"
	"strings"
)

func init() { registerPages(communityPages) }

func communityPages(s *Site) {
	s.Page("/featured", core.Public, "精选", "community-featured", communityFeatured)
	s.Page("/featured/{issue}", core.Public, "精选专栏", "community-issue", communityIssue)
	s.Page("/admin/featured", core.Admin, "精选专栏", "community-featured-admin", func(r *core.Request) (any, error) { return api(r, "/api/admin/featured") })
	s.Page("/admin/featured/{issue}/edit", core.Admin, "编辑精选", "community-editor", communityIssue)
	s.Page("/feedback", core.User, "反馈问题", "community-feedback", communityFeedback)
	s.Page("/feedback/{ticketId}", core.User, "反馈详情", "community-ticket", communityFeedback)
	s.Page("/admin/feedback", core.Admin, "问题反馈", "community-feedback", communityFeedback)
	s.Page("/admin/feedback/{ticketId}", core.Admin, "处理反馈", "community-ticket", communityFeedback)
	s.Page("/admin", core.Admin, "管理", "community-admin", communityAdmin)
	s.Page("/admin/operations", core.Admin, "操作记录", "community-operations", communityOperations)
	s.Page("/admin/imports", core.Admin, "插件清单导入", "community-imports", communityImports)
	s.Page("/admin/imports/{batchId}", core.Admin, "导入批次", "community-batch", communityBatch)
}

func communityList(r *core.Request, keys ...string) (core.M, error) {
	q := url.Values{}
	for _, k := range append(keys, "page") {
		if v := r.Query(k); v != "" {
			q.Set(k, v)
		}
	}
	data, err := api(r, "/api"+r.R.URL.Path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	p, _ := data["page"].(float64)
	for name, step := range map[string]int{"previous": -1, "next": 1} {
		q.Set("page", strconv.Itoa(int(p)+step))
		data[name] = "?" + q.Encode()
	}
	return data, nil
}
func communityFeatured(r *core.Request) (any, error) {
	data, err := communityList(r)
	if err != nil {
		return nil, err
	}
	if r.UserID != "" {
		sub, e := api(r, "/api/featured/subscription")
		if e != nil {
			return nil, e
		}
		data["loggedIn"] = true
		data["subscribed"] = sub["subscribed"]
	}
	data["admin"] = r.Role == "admin"
	return data, nil
}
func communityIssue(r *core.Request) (any, error) {
	n, e := strconv.Atoi(r.Param("issue"))
	if e != nil || n < 1 {
		return nil, core.Missing()
	}
	path := "/api/featured/"
	if strings.HasPrefix(r.R.URL.Path, "/admin/") {
		path = "/api/admin/featured/"
	}
	data, e := api(r, path+strconv.Itoa(n))
	if e != nil {
		return nil, e
	}
	data["admin"] = r.Role == "admin"
	for _, v := range data["items"].([]any) {
		row := v.(core.M)
		plugin := row["plugin"].(core.M)
		label, _ := plugin["displayName"].(string)
		if label == "" {
			label, _ = plugin["repositoryFullName"].(string)
		}
		if label != "" {
			row["initial"] = strings.ToUpper(string([]rune(label)[0]))
		}
		if link, _ := row["detailUrl"].(string); link != "" && !strings.HasPrefix(strings.ToLower(link), "https://") {
			row["detailUrl"] = nil
		}
	}
	return data, nil
}

type communityOption struct{ Key, Label string }

var communityKinds = []communityOption{{"bug", "功能异常"}, {"feature", "功能建议"}, {"content", "内容问题"}, {"account", "账号问题"}, {"other", "其他"}}
var communityStatuses = []communityOption{{"open", "待处理"}, {"acknowledged", "已确认"}, {"all", "全部"}, {"fixed", "已修复"}, {"duplicate", "重复"}, {"wontfix", "不修"}, {"unreproducible", "无法复现"}}

func communityLabel(options []communityOption, key any) string {
	for _, o := range options {
		if o.Key == key {
			return o.Label
		}
	}
	return ""
}
func communityFeedback(r *core.Request) (any, error) {
	admin := strings.HasPrefix(r.R.URL.Path, "/admin/")
	base := "/feedback"
	if admin {
		base = "/admin/feedback"
	}
	id := r.Param("ticketId")
	var d core.M
	var e error
	if id != "" {
		d, e = api(r, "/api"+base+"/"+url.PathEscape(id))
	} else if admin {
		d, e = communityList(r, "status", "kind")
	} else {
		d, e = communityList(r, "from")
	}
	if e != nil {
		return nil, e
	}
	d["base"] = base
	d["admin"] = admin
	decorate := func(t core.M) {
		t["kindLabel"] = communityLabel(communityKinds, t["kind"])
		t["statusLabel"] = communityLabel(communityStatuses, t["status"])
	}
	if id != "" {
		decorate(d)
		actions := []communityOption{{"acknowledge", "确认问题"}, {"fix", "标记已修复"}, {"duplicate", "标为重复"}, {"wontfix", "决定不修"}, {"unreproducible", "无法复现"}, {"reopen", "重新打开"}}
		for _, raw := range d["records"].([]any) {
			record := raw.(core.M)
			record["label"] = communityLabel(actions, record["action"])
		}
		if d["status"] == "open" || d["status"] == "acknowledged" {
			d["actions"] = actions[:5]
		} else {
			d["actions"] = actions[5:]
		}
		return d, nil
	}
	d["kinds"] = communityKinds
	d["statuses"] = communityStatuses
	status, kind := r.Query("status"), r.Query("kind")
	if communityLabel(communityStatuses, status) == "" {
		status = "open"
	}
	if communityLabel(communityKinds, kind) == "" {
		kind = "all"
	}
	d["status"] = status
	d["kind"] = kind
	from := strings.TrimSpace(r.Query("from"))
	if strings.HasPrefix(from, "/") && !strings.HasPrefix(from, "//") && !strings.Contains(from, `\`) && len([]rune(from)) <= 1000 {
		d["from"] = from
	}
	for _, raw := range d["items"].([]any) {
		decorate(raw.(core.M))
	}
	return d, nil
}
