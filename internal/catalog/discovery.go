package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"review/internal/core"
	"time"
)

var nonShippable = regexp.MustCompile(`(?i)(^|/)(tests?|__tests__|fixtures?|__fixtures__|examples?|e2e)(/|$)`)

type candidate struct{ base, fullName, html, branch string }

func (g *github) candidates(q string, pages, size int) ([]candidate, error) {
	seen := map[string]bool{}
	out := []candidate{}
	for page := 1; page <= min(5, pages); page++ {
		v, e := g.get(fmt.Sprintf("/search/repositories?q=%s&sort=updated&order=desc&per_page=%d&page=%d", url.QueryEscape(q), min(100, size), page), true)
		if e == errNotFound {
			return nil, provider("访问 GitHub 失败：HTTP 404。")
		}
		if e != nil {
			return nil, e
		}
		items, ok := object(v)["items"].([]any)
		if !ok {
			return nil, provider("GitHub 返回的搜索结果格式不合法。")
		}
		if len(items) == 0 {
			break
		}
		for _, entry := range items {
			m := object(entry)
			owner, repo, fullName := text(object(m["owner"])["login"]), text(m["name"]), text(m["full_name"])
			if !ownerRE.MatchString(owner) || !repoRE.MatchString(repo) || repo == "." || repo == ".." || fullName == "" || seen[fullName] || m["archived"] == true || m["private"] == true {
				continue
			}
			seen[fullName] = true
			html, branch := text(m["html_url"]), text(m["default_branch"])
			if html == "" {
				html = "https://github.com/" + fullName
			}
			if branch == "" {
				branch = "main"
			}
			out = append(out, candidate{base: "/repos/" + owner + "/" + repo, fullName: fullName, html: html, branch: branch})
		}
	}
	return out, nil
}

type summary struct {
	RunKey    string `json:"runKey"`
	Query     string `json:"query"`
	Searched  int    `json:"searchedRepos"`
	Truncated bool   `json:"truncated"`
	Reason    any    `json:"truncatedReason"`
	Found     int    `json:"pluginsFound"`
	Accepted  int    `json:"accepted"`
	Created   int    `json:"created"`
	Refreshed int    `json:"refreshed"`
	Skipped   []M    `json:"skipped"`
	Used      int    `json:"requestsUsed"`
}

func (s *summary) truncate(reason string) { s.Truncated = true; s.Reason = reason }
func (s *summary) skip(raw, code, reason string) {
	s.Skipped = append(s.Skipped, M{"url": raw, "code": code, "reason": reason})
}
func (s *summary) reject(raw string, e error) error {
	var d *core.Error
	if errors.As(e, &d) && (d.Code == "input_invalid" || d.Code == "target_unavailable") {
		s.skip(raw, d.Code, d.Message)
		return nil
	}
	return e
}
func (g *github) run(db *sql.DB, taskID string, b M, s *summary) error {
	number := func(snake, camel string, fallback int) int {
		for _, key := range []string{snake, camel} {
			if v, ok := b[key].(float64); ok && int(v) > 0 {
				return int(v)
			}
		}
		return fallback
	}
	maxCandidates, maxPlugins := number("max_candidates", "maxCandidates", 12), number("max_plugins", "maxPlugins", 30)
	g.discovery = true
	g.max = number("max_requests", "maxRequests", 400)
	repos, e := g.candidates(s.Query, number("search_pages", "searchPages", 2), number("per_page", "perPage", 30))
	if e != nil {
		return e
	}
	s.Searched = len(repos)
	if len(repos) > maxCandidates {
		s.truncate(fmt.Sprintf("候选仓库超过单轮上限（%d > %d）", len(repos), maxCandidates))
		repos = repos[:maxCandidates]
	}
	for _, repo := range repos {
		if s.Accepted >= maxPlugins {
			s.truncate(fmt.Sprintf("已达单轮收录上限（%d 个）", maxPlugins))
			break
		}
		dirs, e := g.dirs(repo.base, repo.branch, true)
		if e != nil {
			if e = s.reject(repo.html, e); e != nil {
				return e
			}
			continue
		}
		if len(dirs) == 0 {
			s.skip(repo.html, "discovery_no_dsh_bundle", "仓库里没有 package.json 声明 dsh.bundle")
			continue
		}
		for _, dir := range dirs {
			if s.Accepted >= maxPlugins {
				s.truncate(fmt.Sprintf("已达单轮收录上限（%d 个）", maxPlugins))
				return nil
			}
			raw := repo.html
			if dir != "." {
				raw += "/tree/" + repo.branch + "/" + dir
			}
			if nonShippable.MatchString(dir) {
				s.skip(raw, "discovery_non_shippable_path", "路径像测试/示例（"+dir+"），不作为可安装插件收录")
				continue
			}
			s.Found++
			result, e := g.accept(db, raw, audit{kind: "system", task: taskID, key: "discover:" + s.RunKey + ":" + repo.fullName + ":" + dir, reason: "自动发现收录（" + defaultQuery + "，第 " + s.RunKey + " 轮）。"}, false)
			if e != nil {
				if e = s.reject(raw, e); e != nil {
					return e
				}
				continue
			}
			s.Accepted++
			if result["created"] == true {
				s.Created++
			} else {
				s.Refreshed++
			}
		}
	}
	return nil
}

// Discover stores progress without completing or re-leasing the job. The queue
// owns terminal states and retries. Quota/budget exhaustion is a partial run,
// not an upstream failure; other failures must be visible to the worker.
func Discover(db *sql.DB, taskID string, payload []byte) error {
	return newGithub(context.Background()).discover(db, taskID, payload)
}
func (g *github) discover(db *sql.DB, taskID string, payload []byte) error {
	if g.offline {
		return core.Fail(503, "discovery_disabled", "已设置 DSH_REVIEW_CATALOG_OFFLINE=1，自动发现被显式禁用，无法访问 GitHub。")
	}
	var b M
	if e := json.Unmarshal(payload, &b); e != nil {
		return core.Invalid("自动发现任务参数无效。")
	}
	var token sql.NullString
	if e := db.QueryRow(`SELECT execution_token FROM background_tasks WHERE task_type='plugin_discovery' AND id=?`, taskID).Scan(&token); e != nil {
		return e
	}
	s := summary{RunKey: text(b["run_key"]), Query: text(b["query"]), Skipped: []M{}}
	if s.RunKey == "" {
		s.RunKey = dailyKey(time.Now())
	}
	if s.Query == "" {
		s.Query = defaultQuery
	}
	switch e := g.run(db, taskID, b, &s); e {
	case errQuota:
		s.truncate("上游限流（HTTP 403/429）：配额耗尽，本轮到此为止，已收录的条目都保留。")
	case errBudget:
		s.truncate(fmt.Sprintf("已达单轮上游请求上限（%d 次）", g.max))
	case nil:
	default:
		return e
	}
	s.Used = g.used
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	res, e := tx.Exec(`UPDATE background_tasks SET progress=?,updated_at=? WHERE id=? AND task_type='plugin_discovery' AND execution_token IS ?`, encode(s), core.Now(), taskID, token)
	if e != nil {
		return e
	}
	n, e := res.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return core.Conflict("发现任务执行权已变更。")
	}
	op := audit{action: "plugin.discovery.run", key: fmt.Sprintf("discovery:%s:%d", taskID, core.Now()), kind: "system", target: "catalog", id: s.RunKey, task: taskID, reason: "系统任务：插件目录自动发现",
		snapshot: M{"query": s.Query, "searched_repos": s.Searched, "truncated": s.Truncated}, changes: M{"created": s.Created, "refreshed": s.Refreshed, "accepted": s.Accepted, "skipped": len(s.Skipped), "requests_used": s.Used}}
	if e = op.record(tx); e != nil {
		slog.Warn("自动发现审计写入失败", "task_id", taskID)
	}
	return tx.Commit()
}
