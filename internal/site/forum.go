package site

import (
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"

	"review/internal/core"
)

func init() { registerPages(forumPages) }

func forumPages(s *Site) {
	s.Page("/forum", core.Public, "讨论区", "forum-home", forumHome)
	s.Page("/forum/{slug}", core.Public, "分区帖子", "forum-board", forumBoard)
	s.Page("/forum/{slug}/{postId}", core.Public, "帖子详情", "forum-post", forumPost)
	s.Page("/forum/new", core.User, "发帖", "forum-new", forumNew)
	s.Page("/forum/edit/{postId}", core.User, "编辑帖子", "forum-edit", forumEdit)
	s.Page("/forum/applications", core.User, "申请新建分区", "forum-applications", func(r *core.Request) (any, error) { return api(r, "/api/forum/applications") })
	s.Page("/admin/forum", core.Admin, "讨论区 · 分区申请", "forum-admin", forumAdmin)
}

func forumHome(r *core.Request) (any, error) {
	data, err := api(r, "/api/forum/boards")
	if err != nil {
		return nil, err
	}
	labels := map[string]string{"everyone": "所有人可发", "admin_only": "仅管理员可发", "whitelist": "仅白名单可发"}
	for _, item := range data["items"].([]any) {
		b := item.(core.M)
		initial, _ := utf8.DecodeRuneInString(strings.TrimSpace(b["name"].(string)))
		b["initial"] = strings.ToUpper(string(initial))
		b["policyLabel"] = labels[b["postingPolicy"].(string)]
	}
	return data, nil
}

func forumPagination(data core.M) {
	page := int(data["page"].(float64))
	data["previous"] = page - 1
	data["next"] = page + 1
}
func forumBoard(r *core.Request) (any, error) {
	path := "/api/forum/boards/" + url.PathEscape(r.Param("slug"))
	b, err := api(r, path)
	if err != nil {
		return nil, err
	}
	sort := "created"
	if r.Query("sort") == "last_reply" {
		sort = "last_reply"
	}
	list, err := api(r, path+"/posts?sort="+sort+"&page="+url.QueryEscape(r.Query("page")))
	if err != nil {
		return nil, err
	}
	forumPagination(list)
	list["board"] = b
	list["sort"] = sort
	list["authenticated"] = r.UserID != ""
	return list, nil
}

func forumPost(r *core.Request) (any, error) {
	path := "/api/forum/posts/" + url.PathEscape(r.Param("postId"))
	p, err := api(r, path)
	if err != nil {
		return nil, err
	}
	if p["boardSlug"] != r.Param("slug") {
		return nil, core.Missing()
	}
	replies, err := api(r, path+"/replies")
	if err != nil {
		return nil, err
	}
	p["replies"] = replies["items"]
	p["user"] = r.UserID
	p["published"] = p["status"] == "published" && p["reviewState"] == "published"
	if r.UserID != "" && p["published"] == true {
		b, err := api(r, "/api/forum/boards/"+url.PathEscape(r.Param("slug")))
		if err != nil {
			return nil, err
		}
		p["canReply"] = b["canPost"]
		p["access"] = b["access"]
		var folder string
		err = r.DB.QueryRow(`SELECT COALESCE((SELECT folder_id FROM post_favorites WHERE post_id=? AND user_id=?),'')`, p["postId"], r.UserID).Scan(&folder)
		if err != nil {
			return nil, err
		}
		p["folder"] = folder
	}
	return p, nil
}
func forumEdit(r *core.Request) (any, error) {
	p, err := api(r, "/api/forum/posts/"+url.PathEscape(r.Param("postId")))
	if err != nil {
		return nil, err
	}
	if p["canEdit"] != true || p["status"] == "deleted" || p["bodyMd"] == nil {
		return nil, core.Missing()
	}
	return p, nil
}
func forumNew(r *core.Request) (any, error) {
	data, err := api(r, "/api/forum/boards")
	if err != nil {
		return nil, err
	}
	draft := core.M{}
	if id := strings.TrimSpace(r.Query("draft")); id != "" && id != "." && id != ".." && !strings.Contains(id, "/") {
		d, err := api(r, "/api/forum/drafts/"+url.PathEscape(id))
		if err != nil {
			var domain *core.Error
			if !errors.As(err, &domain) || (domain.Status != 400 && domain.Status != 404) {
				return nil, err
			}
		} else {
			draft = d
		}
	}
	boards := []core.M{}
	var selected core.M
	for _, item := range data["items"].([]any) {
		b := item.(core.M)
		if b["canPost"] != true {
			continue
		}
		boards = append(boards, b)
		if selected == nil || b["slug"] == draft["boardSlug"] || (selected["slug"] != draft["boardSlug"] && b["slug"] == r.Query("board")) {
			selected = b
		}
	}
	return core.M{"boards": boards, "selected": selected, "draft": draft, "mustReselect": len(draft) > 0 && draft["boardSlug"] != selected["slug"]}, nil
}
func forumAdmin(r *core.Request) (any, error) {
	status := r.Query("status")
	if status != "approved" && status != "rejected" {
		status = "pending"
	}
	data, err := api(r, "/api/admin/forum/applications?status="+status+"&page="+url.QueryEscape(r.Query("page")))
	if err != nil {
		return nil, err
	}
	forumPagination(data)
	data["status"] = status
	return data, nil
}
