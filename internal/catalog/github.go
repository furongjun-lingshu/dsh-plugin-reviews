package catalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"review/internal/core"
	"strings"
	"time"
)

var ownerRE = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?$`)
var repoRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
var gitSuffix = regexp.MustCompile(`(?i)\.git$`)

// ParseImportURL is shared by bulk imports and admission. The first tree
// component is the ref; only the case-sensitive subpath is part of identity.
func ParseImportURL(raw string) (owner, repo, dir string, err error) {
	bad := func(msg string) (string, string, string, error) { return "", "", "", invalid("url", msg) }
	if text(raw) == "" {
		return bad("请填写 GitHub 仓库或子目录链接。")
	}
	u, e := url.Parse(text(raw))
	if e != nil || !u.IsAbs() {
		return bad("链接格式无效，请粘贴完整的 https://github.com/owner/repo 链接。")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return bad("只支持 http/https 链接。")
	}
	host := strings.ToLower(u.Hostname())
	if host != "github.com" && host != "www.github.com" {
		return bad("目前只支持 github.com 上的仓库链接。")
	}
	parts := strings.FieldsFunc(path.Clean(u.EscapedPath()), func(r rune) bool { return r == '/' })
	if len(parts) < 2 {
		return bad("链接缺少仓库名，应为 https://github.com/<owner>/<repo>。")
	}
	owner, repo = parts[0], gitSuffix.ReplaceAllString(parts[1], "")
	if !ownerRE.MatchString(owner) {
		return bad("仓库所有者名称无效：" + owner)
	}
	if !repoRE.MatchString(repo) || repo == "." || repo == ".." {
		return bad("仓库名称无效：" + parts[1])
	}
	if len(parts) > 2 {
		switch strings.ToLower(parts[2]) {
		case "tree":
		case "blob":
			return bad("该链接指向单个文件，请改为插件所在的目录链接。")
		default:
			return bad("该链接不是仓库或子目录链接，请提交仓库首页或 tree/<分支>/<子目录> 链接。")
		}
	}
	dir = "."
	if len(parts) > 4 {
		dir = strings.Join(parts[4:], "/")
	}
	return
}

type github struct {
	ctx       context.Context
	transport http.RoundTripper
	token     string
	offline   bool
	discovery bool
	max, used int
	backoff   time.Duration
}

func newGithub(ctx context.Context) *github {
	return &github{ctx: ctx, transport: http.DefaultTransport, token: text(os.Getenv("GITHUB_TOKEN")), offline: os.Getenv("DSH_REVIEW_CATALOG_OFFLINE") == "1", backoff: 400 * time.Millisecond}
}

var errBudget = errors.New("discovery request budget exhausted")
var errQuota = errors.New("discovery rate limited")
var errNotFound = errors.New("github 404")

func provider(msg string) error { return core.Fail(503, "provider_unavailable", msg) }
func object(v any) M            { m, _ := v.(M); return m }
func array(v any) []any         { a, _ := v.([]any); return a }
func (g *github) get(endpoint string, discover bool) (any, error) {
	if g.offline {
		return nil, core.Fail(503, "provider_not_configured", "已设置 DSH_REVIEW_CATALOG_OFFLINE=1，无法访问 GitHub。")
	}
	maxTries, timeout, ua := 1, 15*time.Second, "dsh-plugin-reviews"
	if discover {
		maxTries, timeout, ua = 3, 20*time.Second, ua+"-discovery"
	}
	client := http.Client{Transport: g.transport, Timeout: timeout, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 5 || r.URL.Scheme != "https" || r.URL.Host != "api.github.com" {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	for attempt := 1; ; attempt++ {
		if g.max > 0 && g.used >= g.max {
			return nil, errBudget
		}
		if attempt > 1 {
			select {
			case <-g.ctx.Done():
				return nil, g.ctx.Err()
			case <-time.After(g.backoff << (attempt - 2)):
			}
		}
		req, e := http.NewRequestWithContext(g.ctx, "GET", "https://api.github.com"+endpoint, nil)
		if e != nil {
			return nil, provider("GitHub 请求地址无效。")
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if g.token != "" {
			req.Header.Set("Authorization", "Bearer "+g.token)
		}
		g.used++
		res, e := client.Do(req)
		if e != nil {
			if attempt < maxTries {
				continue
			}
			return nil, provider(fmt.Sprintf("访问 GitHub 失败：网络请求失败或超时（共 %d 次尝试）。", attempt))
		}
		body, e := io.ReadAll(io.LimitReader(res.Body, 16<<20))
		res.Body.Close()
		if e != nil {
			if attempt < maxTries {
				continue
			}
			return nil, provider("读取 GitHub 响应失败。")
		}
		var value any
		e = json.Unmarshal(body, &value)
		status := res.StatusCode
		if status >= 200 && status < 300 {
			if e != nil {
				return nil, provider("GitHub 返回了无法解析的响应体。")
			}
			return value, nil
		}
		if status == 404 {
			return nil, errNotFound
		}
		msg := clip(text(object(value)["message"]), 160)
		quota := status == 429 || status == 403 && (res.Header.Get("X-RateLimit-Remaining") == "0" || strings.Contains(strings.ToLower(msg), "rate limit"))
		if status == 403 && !quota && g.discovery {
			return nil, missing("上游拒绝访问该资源：HTTP 403，" + msg)
		}
		if (status >= 500 || quota) && attempt < maxTries {
			continue
		}
		if quota && g.discovery {
			return nil, errQuota
		}
		if t := res.Header.Get("Retry-After"); t != "" {
			msg += "（建议 " + t + " 秒后重试）"
		}
		return nil, provider(fmt.Sprintf("访问 GitHub 失败：HTTP %d，%s（共 %d 次尝试）。", status, msg, attempt))
	}
}

type repository struct {
	id, name, html, branch               string
	desc, topics, login, avatar, updated any
	archived                             bool
}

func (g *github) repository(base string) (repository, error) {
	var repo repository
	v, e := g.get(base, false)
	if e == errNotFound {
		return repo, invalid("url", "该仓库不存在或不可公开访问，请检查链接。")
	}
	if e != nil {
		return repo, e
	}
	m := object(v)
	id, ok := m["id"].(float64)
	if !ok || id <= 0 || id != float64(int64(id)) || text(m["full_name"]) == "" || text(m["html_url"]) == "" {
		return repo, provider("GitHub 仓库响应缺少稳定的数字 ID 或必要字段，无法确认仓库身份。")
	}
	if m["private"] == true {
		return repo, invalid("url", "该仓库不存在或不可公开访问，请检查链接。")
	}
	owner := object(m["owner"])
	repo = repository{id: fmt.Sprint(int64(id)), name: text(m["full_name"]), html: text(m["html_url"]), branch: text(m["default_branch"]), archived: m["archived"] == true,
		desc: nullable(clip(text(m["description"]), 2000)), login: nullable(clip(text(owner["login"]), 200)), avatar: nullable(clip(text(owner["avatar_url"]), 1000))}
	if repo.branch == "" {
		repo.branch = "HEAD"
	}
	if t, e := time.Parse(time.RFC3339, text(m["updated_at"])); e == nil && t.UnixMilli() >= 0 {
		repo.updated = t.UnixMilli()
	}
	topics := []string{}
	seen := map[string]bool{}
	for _, raw := range array(m["topics"]) {
		s := strings.ToLower(text(raw))
		if s != "" && length(s) <= 64 && !seen[s] {
			topics = append(topics, s)
			seen[s] = true
		}
		if len(topics) == 50 {
			break
		}
	}
	if len(topics) > 0 {
		repo.topics = encode(topics)
	}
	return repo, nil
}
func contents(base, file string) string {
	parts := strings.Split(file, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return base + "/contents/" + strings.Join(parts, "/")
}

type manifest struct {
	name, desc, author, version any
	bundle                      string
}

func (g *github) manifest(base, dir string, discover bool) (*manifest, error) {
	data, e := g.get(contents(base, path.Join(dir, "package.json")), discover)
	if e == errNotFound {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	m := object(data)
	if enc, ok := m["encoding"]; ok && enc != "base64" {
		return nil, nil
	}
	body, e := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(text(m["content"])), ""))
	if e != nil {
		return nil, nil
	}
	var pkg M
	if json.Unmarshal(body, &pkg) != nil {
		return nil, nil
	}
	bundle := object(pkg["dsh"])["bundle"]
	if bundle == nil {
		return nil, nil
	}
	patch := text(bundle)
	if raw := object(bundle)["patch"]; raw != nil {
		patch = text(raw)
		for _, v := range array(raw) {
			patch = text(v)
			if patch != "" || discover {
				break
			}
		}
	}
	resolved := ""
	if patch != "" {
		anchor := "/" + dir
		if strings.HasPrefix(patch, "/") {
			anchor = "/"
		}
		resolved = strings.TrimPrefix(path.Join(anchor, patch), "/")
	}
	author := text(pkg["author"])
	if author == "" {
		author = text(object(pkg["author"])["name"])
	}
	return &manifest{name: nullable(clip(text(pkg["name"]), 200)), desc: nullable(clip(text(pkg["description"]), 2000)), author: nullable(clip(author, 200)), version: nullable(clip(text(pkg["version"]), 100)), bundle: resolved}, nil
}

var ignoreHint = regexp.MustCompile(`(^|/)(node_modules|\.git|dist|build|out|coverage)/`)

func (g *github) dirs(base, branch string, discover bool) ([]string, error) {
	v, e := g.get(base+"/git/trees/"+url.PathEscape(branch)+"?recursive=1", discover)
	if e == errNotFound {
		return nil, missing("仓库树不存在或不可访问。")
	}
	if e != nil {
		return nil, e
	}
	nodes, ok := object(v)["tree"].([]any)
	if !ok {
		return nil, provider("GitHub 返回的仓库树格式不合法。")
	}
	limit := 12
	if discover {
		limit = 80
	}
	out := []string{}
	for _, node := range nodes {
		n := object(node)
		p := text(n["path"])
		if n["type"] != "blob" || path.Base(p) != "package.json" || strings.Contains("/"+p, "/node_modules/") || (!discover && ignoreHint.MatchString(p)) {
			continue
		}
		if limit == 0 {
			break
		}
		limit--
		dir := path.Dir(p)
		m, err := g.manifest(base, dir, discover)
		if err == errBudget || (err != nil && discover) {
			return nil, err
		}
		if m != nil && (!discover || m.bundle != "") {
			out = append(out, dir)
		}
	}
	return out, nil
}
