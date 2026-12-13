package catalog

import (
	"database/sql"
	"fmt"
	"review/internal/core"
	"strings"
)

const acceptAction = "catalog.accept_plugin_submission"
const submitBucket = "rate_limits.plugin_submissions_per_hour"

func submit(r *core.Request) (any, error) {
	var b M
	if e := r.Bind(&b); e != nil {
		return nil, e
	}
	raw, ok := b["url"].(string)
	key, ok2 := b["requestKey"].(string)
	if !ok || !ok2 {
		return nil, &core.Error{Status: 400, Code: "input_invalid", Message: "缺少仓库链接或请求标识。", Fields: []M{{"path": "url", "message": "必填"}, {"path": "requestKey", "message": "必填"}}}
	}
	return limited(r, submitBucket, func() (M, bool, error) {
		result, e := userAccept(r, raw, key, false)
		return result, result["replayed"] == false, e
	})
}
func userAccept(r *core.Request, raw, key string, dry bool) (M, error) {
	if r.UserID == "" {
		return nil, core.Fail(401, "unauthenticated", "收录插件需要先登录。")
	}
	if r.Status != "active" {
		return nil, core.Forbidden()
	}
	return newGithub(r.R.Context()).accept(r.DB, raw, audit{kind: "user", user: r.UserID, key: key, reason: "用户提交插件收录。"}, dry)
}

// ImportPlugin is called by the admin batch importer after its own budget
// and existing-plugin checks. A successful dry run creates no records.
func ImportPlugin(r *core.Request, raw, key string, dry bool) (pluginID, message string, err error) {
	return NewImportRunner(r, 0)(raw, key, dry)
}

// NewImportRunner shares a request counter across one sequential import batch.
func NewImportRunner(r *core.Request, max int) func(raw, key string, dry bool) (pluginID, message string, err error) {
	g := newGithub(r.R.Context())
	g.max = max
	return func(raw, key string, dry bool) (pluginID, message string, err error) {
		if r.Role != "admin" || r.Status != "active" || r.UserID == "" {
			return "", "", core.Forbidden()
		}
		result, e := g.accept(r.DB, raw, audit{kind: "user", user: r.UserID, key: key, reason: "用户提交插件收录。"}, dry)
		if e == errBudget {
			return "", "", core.Fail(400, "budget_exhausted", "本轮请求预算已用尽，留待下一轮")
		}
		if e != nil {
			return "", "", e
		}
		if dry {
			return "", text(result["message"]), nil
		}
		msg := "已收录"
		if result["created"] != true {
			msg = "已存在：关联到既有插件"
		}
		return text(result["pluginId"]), msg, nil
	}
}

type receiptDB interface{ QueryRow(string, ...any) *sql.Row }

func replay(db receiptDB, key, digest string) (M, error) {
	var target, id string
	var old sql.NullString
	e := db.QueryRow(`SELECT target_type,target_id,json_extract(changes,'$.request_digest') FROM operation_records WHERE action_type=? AND operation_key=?`, acceptAction, key).Scan(&target, &id, &old)
	if e == sql.ErrNoRows {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if old.String != digest {
		return nil, core.Fail(409, "request_key_reused", "同一请求标识已被用于另一次收录提交。")
	}
	return M{"pluginId": id, "repositoryId": strings.TrimPrefix(target, "plugin:"), "created": false, "replayed": true, "status": "accepted"}, nil
}
func (g *github) accept(db *sql.DB, raw string, op audit, dry bool) (M, error) {
	if !dry && text(op.key) == "" {
		return nil, invalid("request_key", "缺少请求标识。")
	}
	owner, name, dir, e := ParseImportURL(raw)
	if e != nil {
		return nil, e
	}
	digest := core.Digest(encode(M{"operation": acceptAction, "url": M{"owner": owner, "repo": name, "pluginPath": dir}}))
	if op.kind == "user" && !dry {
		if old, e := replay(db, op.key, digest); e != nil || old != nil {
			return old, e
		}
	}
	base := "/repos/" + owner + "/" + name
	repo, e := g.repository(base)
	if e != nil {
		return nil, e
	}
	if repo.archived && !dry {
		return nil, missing("该仓库已归档，不接受新的插件收录。")
	}
	m, e := g.manifest(base, dir, false)
	if e != nil {
		return nil, e
	}
	if m == nil {
		if dir == "." && !dry && op.kind == "user" {
			dirs, hintErr := g.dirs(base, repo.branch, false)
			if hintErr == errBudget {
				return nil, hintErr
			}
			if len(dirs) == 1 {
				return nil, invalid("url", fmt.Sprintf("这个仓库的 DSH 插件在子目录 %s，不在根目录。请改用这个链接提交：https://github.com/%s/%s/tree/HEAD/%s", dirs[0], owner, name, dirs[0]))
			}
			if len(dirs) > 1 {
				return nil, invalid("url", "这个仓库里有多个 DSH 插件："+strings.Join(dirs, "、")+"。请把链接填到具体的那一个子目录。")
			}
		}
		return nil, invalid("url", "该目录下的 package.json 没有声明 dsh.bundle，无法作为 DSH 插件收录。")
	}
	if m.bundle == "" {
		return nil, invalid("url", "dsh.bundle 声明为空，无法确定插件配置文件。")
	}
	file, e := g.get(contents(base, m.bundle), false)
	if e != nil && e != errNotFound {
		return nil, e
	}
	if e == errNotFound || object(file) == nil || object(file)["type"] == "dir" {
		return nil, invalid("url", "dsh.bundle 引用的配置文件不存在："+m.bundle)
	}
	if dry {
		msg := "预演通过（未入库）：" + repo.name
		if dir != "." {
			msg += " / " + dir
		}
		return M{"message": msg}, nil
	}
	// No network operations below this point. Recheck the receipt after acquiring
	// the write lock: two callers may have concurrently passed the initial lookup.
	tx, e := db.BeginTx(g.ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	prior, e := replay(tx, op.key, digest)
	if e != nil {
		return nil, e
	}
	if prior != nil && op.kind == "user" {
		return prior, nil
	}
	now := core.Now()
	var repoID string
	e = tx.QueryRow(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,is_archived,availability_state,description,topics,owner_login,owner_avatar_url,repo_updated_at,last_checked_at,last_successful_check_at,created_at,updated_at)
 VALUES(?,?,?,?,0,'available',?,?,?,?,?,?,?,?,?) ON CONFLICT(github_repository_id) DO UPDATE SET
 full_name=excluded.full_name,html_url=excluded.html_url,is_archived=0,availability_state='available',description=excluded.description,
 topics=excluded.topics,owner_login=excluded.owner_login,owner_avatar_url=excluded.owner_avatar_url,repo_updated_at=excluded.repo_updated_at,
 last_checked_at=excluded.last_checked_at,last_successful_check_at=excluded.last_successful_check_at,updated_at=excluded.updated_at RETURNING id`, core.ID(), repo.id, repo.name, repo.html, repo.desc, repo.topics, repo.login, repo.avatar, repo.updated, now, now, now, now).Scan(&repoID)
	if e != nil {
		return nil, e
	}
	freshID := core.ID()
	var id string
	e = tx.QueryRow(`INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at,display_name,description,author_login,manifest_version,info_updated_at)
 VALUES(?,?,?,?,?,?,?,?,?,?) ON CONFLICT(repository_id,plugin_path) DO UPDATE SET updated_at=excluded.updated_at,
 author_login=excluded.author_login,manifest_version=excluded.manifest_version,info_updated_at=excluded.info_updated_at,
 display_name=CASE WHEN EXISTS(SELECT 1 FROM plugin_field_overrides WHERE plugin_id=plugins.id AND field_key='display_name') THEN plugins.display_name ELSE excluded.display_name END,
 description=CASE WHEN EXISTS(SELECT 1 FROM plugin_field_overrides WHERE plugin_id=plugins.id AND field_key='description') THEN plugins.description ELSE excluded.description END RETURNING id`, freshID, repoID, dir, now, now, m.name, m.desc, m.author, m.version, now).Scan(&id)
	if e != nil {
		return nil, e
	}
	created := id == freshID
	if prior == nil {
		op.action, op.target, op.id = acceptAction, "plugin:"+repoID, id
		op.snapshot = M{"url": raw, "owner": owner, "repo": name, "plugin_path": dir}
		op.changes = M{"request_digest": digest, "created": created, "bundle_path": m.bundle}
		if e = op.record(tx); e != nil {
			return nil, e
		}
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return M{"pluginId": id, "repositoryId": repoID, "created": created, "replayed": false, "status": "accepted"}, nil
}
