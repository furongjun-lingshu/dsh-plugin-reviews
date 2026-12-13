package site

import (
	"database/sql"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"review/internal/core"
)

func init() { registerPages(memberPages) }
func memberPages(s *Site) {
	s.Page("/me", core.User, "我的评测", "member-me", memberReviews)
	s.Page("/me/favorites", core.Public, "我的收藏", "member-favorites", func(r *core.Request) (any, error) {
		dest := "/me/favorites/plugins"
		if q := memberSearch(r); q != "" {
			dest += "?q=" + url.QueryEscape(q)
		}
		http.Redirect(r.W, r.R, dest, http.StatusTemporaryRedirect)
		return core.Written, nil
	})
	for _, kind := range []string{"plugin", "pack", "post"} {
		s.Page("/me/favorites/"+kind+"s", core.User, "我的收藏", "member-favorites", func(r *core.Request) (any, error) { return memberFavorites(r, kind) })
	}
	s.Page("/me/favorites/{folderId}", core.User, "收藏夹", "member-favorites", func(r *core.Request) (any, error) { return memberFavorites(r, "") })
	s.Page("/me/my-plugins", core.User, "我的插件", "member-plugins", memberPlugins)
	s.Page("/me/notifications", core.User, "我的通知", "member-notifications", memberNotifications)
	s.Page("/me/posts", core.User, "我的帖子", "member-posts", memberPosts)
	s.Page("/me/settings", core.User, "个人设置", "member-settings", memberProfile)
	s.Page("/onboarding", core.Public, "资料确认", "member-onboarding", memberProfile)
	s.Page("/admin/roles", core.Admin, "身份申请审核", "member-admin", memberAdmin)
	s.Page("/admin/plugins/ownerships", core.Admin, "插件认领审核", "member-admin", memberAdmin)
}
func memberSearch(r *core.Request) string {
	q := []rune(strings.TrimSpace(r.Query("q")))
	return string(q[:min(len(q), 100)])
}
func memberRows(m core.M, key string) []core.M {
	items, _ := m[key].([]any)
	out := make([]core.M, 0, len(items))
	for _, v := range items {
		if item, ok := v.(core.M); ok {
			out = append(out, item)
		}
	}
	return out
}
func memberFavorites(r *core.Request, kind string) (any, error) {
	folder := r.Param("folderId")
	var name string
	var def bool
	if kind == "" {
		err := r.DB.QueryRow(`SELECT target_kind,name,is_default FROM favorite_folders WHERE id=? AND user_id=?`, folder, r.UserID).Scan(&kind, &name, &def)
		if err == sql.ErrNoRows {
			return nil, core.Missing()
		}
		if err != nil {
			return nil, err
		}
	}
	data, err := api(r, "/api/me/favorites?kind="+url.QueryEscape(kind))
	if err != nil {
		return nil, err
	}
	q := ""
	key := "items"
	if kind == "plugin" {
		key = "plugins"
		if folder == "" {
			q = memberSearch(r)
		}
	}
	entries := []core.M{}
	for _, item := range memberRows(data, key) {
		if folder != "" && item["folderId"] != folder {
			continue
		}
		if q != "" {
			found := false
			for _, k := range []string{"displayName", "repositoryFullName"} {
				v, _ := item[k].(string)
				if strings.Contains(strings.ToLower(v), strings.ToLower(q)) {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		entries = append(entries, item)
	}
	data["q"], data["folderId"], data["folderName"], data["isDefault"], data["entries"], data["admin"] = q, folder, name, def, entries, r.Role == "admin"
	return data, nil
}
func memberPlugins(r *core.Request) (any, error) {
	data, err := api(r, "/api/me/plugins")
	if err != nil {
		return nil, err
	}
	verified, other := []core.M{}, []core.M{}
	for _, item := range memberRows(data, "plugins") {
		if item["ownershipStatus"] == "verified" {
			verified = append(verified, item)
		} else {
			other = append(other, item)
		}
	}
	data["verified"], data["other"] = verified, other
	return data, nil
}
func memberNotifications(r *core.Request) (any, error) {
	unread := r.Query("unread_only") == "1"
	path := "/api/me/notifications?limit=50"
	if unread {
		path += "&unread_only=1"
	}
	data, err := api(r, path)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{"forum_reply": "回复了你的帖子", "forum_reply_to_reply": "回复了你的发言", "forum_board_application": "处理了你的分区申请", "feedback_result": "处理了你的反馈", "featured_published": "发布了精选", "moderation_result": "更新了审核结果", "role_application_result": "处理了你的身份申请", "plugin_claim_result": "处理了你的插件认领", "comment_on_content": "评论了你的内容", "reply_to_comment": "回复了你的评论"}
	for _, item := range memberRows(data, "items") {
		k, _ := item["kind"].(string)
		item["label"] = labels[k]
	}
	data["unread"] = unread
	return data, nil
}
func memberPosts(r *core.Request) (any, error) {
	tab := r.Query("tab")
	if tab != "drafts" && tab != "deleted" {
		tab = "published"
	}
	page, err := strconv.Atoi(r.Query("page"))
	if err != nil || page < 1 {
		page = 1
	}
	path := "/api/me/forum-posts?status=" + tab + "&page=" + strconv.Itoa(page)
	if tab == "drafts" {
		path = "/api/forum/drafts"
	}
	data, err := api(r, path)
	if err != nil {
		return nil, err
	}
	data["tab"], data["prev"], data["next"] = tab, page-1, page+1
	return data, nil
}
func memberReturn(raw string) string {
	if !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\\\t\r\n") {
		return "/"
	}
	return raw
}
func memberProfile(r *core.Request) (any, error) {
	onboarding := r.R.URL.Path == "/onboarding"
	if r.UserID == "" {
		return core.M{"anonymous": true}, nil
	}
	var name, provider, profile, status string
	var created int64
	var login *int64
	err := r.DB.QueryRow(`SELECT u.nickname,coalesce(ei.provider_username,''),coalesce(ei.profile_url,''),u.account_status,u.created_at,u.last_login_at
  FROM users u LEFT JOIN external_identities ei ON ei.user_id=u.id AND ei.provider='github' WHERE u.id=?`, r.UserID).Scan(&name, &provider, &profile, &status, &created, &login)
	if err != nil {
		return nil, err
	}
	data := core.M{"nickname": name, "provider": provider, "profile": profile, "admin": r.Role == "admin", "created": created, "disabled": status == "disabled", "returnTo": "/me", "onboarding": onboarding}
	if login != nil {
		data["login"] = *login
	}
	if onboarding {
		data["returnTo"] = memberReturn(r.Query("returnTo"))
		return data, nil
	}
	prefs, err := api(r, "/api/me/preferences")
	if err != nil {
		return nil, err
	}
	data["autosave"] = int(prefs["editorAutosaveSeconds"].(float64))
	data["intervals"] = []int{0, 3, 5, 10, 30}
	enabled, err := r.App.Enabled("roles.enabled", true)
	if err != nil {
		return nil, err
	}
	if enabled {
		roles, err := api(r, "/api/me/roles")
		if err != nil {
			return nil, err
		}
		data["panel"], data["days"] = roles["panel"], roles["cooldownDays"]
	}
	var held, boards string
	err = r.DB.QueryRow(`SELECT coalesce((SELECT group_concat(CASE role_type WHEN 'reviewer' THEN '测评员' ELSE '开发者' END,'、') FROM user_roles WHERE user_id=?1 AND status='active'), '暂无（可在下方申请）'),
 coalesce((SELECT group_concat(b.name||CASE m.role WHEN 'owner' THEN '（区长）' ELSE '（协管）' END,'、') FROM forum_board_moderators m JOIN forum_boards b ON b.id=m.board_id WHERE m.user_id=?1),'')`, r.UserID).Scan(&held, &boards)
	if err != nil {
		return nil, err
	}
	data["held"], data["boards"] = held, boards
	return data, nil
}
func memberAdmin(r *core.Request) (any, error) {
	roles := r.R.URL.Path == "/admin/roles"
	route := "plugin-ownerships"
	if roles {
		route = "role-applications"
	}
	data, err := api(r, "/api/admin/"+route+"?status="+url.QueryEscape(r.Query("status")))
	if err != nil {
		return nil, err
	}
	data["roles"] = roles
	data["route"] = route
	labels := map[string]string{"pending": "待审", "verified": "已通过", "approved": "已通过", "rejected": "已驳回", "withdrawn": "已撤回"}
	for _, item := range memberRows(data, "items") {
		status, id := item["ownershipStatus"], item["ownershipId"]
		if roles {
			status, id = item["status"], item["id"]
		}
		item["label"], item["pending"], item["rowId"] = labels[status.(string)], status == "pending", id
	}
	return data, nil
}
