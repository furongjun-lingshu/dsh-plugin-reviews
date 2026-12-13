package community

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"review/internal/core"
)

type definition struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Kind        string `json:"kind"`
	Default     any    `json:"defaultValue"`
	Min         *int   `json:"min,omitempty"`
	Max         *int   `json:"max,omitempty"`
	Unit        string `json:"unit,omitempty"`
}

func number(key, label, description string, value, min, max int, unit string) definition {
	return definition{key, label, description, "integer", float64(value), &min, &max, unit}
}
func flag(key, label, description string) definition {
	return definition{Key: key, Label: label, Description: description, Kind: "boolean", Default: true}
}

var definitions = []definition{
	number("rate_limits.comment_changes_per_minute", "评论变更频率上限", "新评论、回复、正文修改**合并计数**（参数与管理规则.md 第 24 行）。", 5, 1, 60, "次/分/用户"),
	number("rate_limits.plugin_submissions_per_hour", "插件提交检查上限", "每个用户每小时最多发起多少次**新的**指定插件提交检查（参数与管理规则.md 第 25 行）。", 10, 1, 200, "次/时/用户"),
	number("rate_limits.reports_per_hour", "举报提交上限", "每个用户每小时最多提交多少次举报（`idea.md §20` 互动三件套之一）。", 20, 1, 200, "次/时/用户"),
	number("rate_limits.corrections_per_hour", "资料纠错提交上限", "每个用户每小时最多提交多少次插件资料纠错（idea.md §2 / §23）。", 10, 1, 200, "次/时/用户"),
	number("rate_limits.feedback_per_hour", "问题反馈提交上限", "每个用户每小时最多提交多少次问题反馈（收件箱型入口，默认值与举报同量级）。", 10, 1, 200, "次/时/用户"),
	number("rate_limits.forum_post_per_hour", "讨论区发帖上限", "每个用户每小时最多在讨论区发布多少个帖子。", 10, 1, 200, "次/时/用户"),
	number("feedback.max_attachments", "反馈截图张数上限", "每条问题反馈最多能挂几张截图。只收 jpeg/png/webp，像素与格式闸复用媒体模块。", 3, 0, 9, "张/条"),
	flag("feedback.enabled", "问题反馈开关", "关闭后隐藏入口、接口返回 404；已存在的票仍可由管理员处理（回滚用）。"),
	number("rate_limits.forum_reply_per_hour", "讨论区回复上限", "每个用户每小时最多在讨论区发表多少条回复（含回复的回复）。", 30, 1, 500, "次/时/用户"),
	number("rate_limits.forum_board_applications_per_day", "分区申请上限", "每个用户每天最多提交多少次新分区申请。", 3, 1, 50, "次/天/用户"),
	{Key: "forum.banned_words", Label: "讨论区违禁词", Description: "逗号分隔。发帖命中这些词会被压成待审，交人工处理；留空则用内置词表。", Kind: "string", Default: ""},
	flag("forum.enabled", "讨论区开关", "关闭后讨论区页面与接口一律 404，不暴露入口。"),
	number("discovery.max_plugins_per_run", "自动发现每轮收录上限", "一轮自动发现最多收录多少个插件。注意上游配额：服务器没配 GitHub token 时核心接口只有 60 次/小时，会再被预算收紧。", 30, 1, 200, "个/轮"),
	number("media.max_image_bytes", "单张图片大小上限", "上传图片的字节上限。只能调到内置硬上限（10MB）以下——再大不是\"可配置\"，是换个方式拖垮磁盘。", 10<<20, 256<<10, 10<<20, "字节"),
	number("media.max_images_per_review", "每篇评测图片上限", "一篇评测（含封面）最多几张图片。与单张大小一起决定\"一篇最多占多少空间\"。", 20, 1, 20, "张"),
	number("imports.max_markdown_bytes", "单份 Markdown 导入上限", "「导入 Markdown」与批量导入时，单个 .md 文件的最大字节数。超限逐篇提示，不影响同批其它文件。", 512<<10, 16<<10, 2<<20, "字节"),
	number("home.latest_review_count", "首页最新评测条数", "首页「最新评测」栏目的条数。桌面端要保证\"一屏不滚动\"，屏高不够时会少显示几条（见 globals.css 的分档）。", 12, 1, 24, "条"),
	number("home.recent_plugin_count", "首页近期更新插件条数", "首页「近期更新插件」栏目的条数。桌面端要保证\"一屏不滚动\"，屏高不够时会少显示几条（见 globals.css 的分档）。", 12, 1, 24, "条"),
	number("catalog.install_check_validity_seconds", "安装核验有效期", "一次成功的安装核验多久内仍算\"已核验通过\"。过期后详情页显示「待复查」，不冒充仍然有效。", 86400, 3600, 30*86400, "秒"),
	flag("discovery.daily_enabled", "每日自动发现", "关掉后 worker 不再排入每天的发现任务（手动「立即发现」不受影响）。"),
	number("roles.application_cooldown_days", "身份申请冷却天数", "被驳回后多少天可以再次申请同一身份。撤回（withdrawn）不受此限，可立即再申请；改成 0 表示没有冷却。", 30, 0, 365, "天"),
	flag("roles.enabled", "身份申请开关", "关闭后隐藏 /me/settings 的申请入口、申请相关接口返回 404；已持有的身份仍然有效（回滚用）。"),
	number("rate_limits.role_applications_per_day", "身份申请提交上限", "每用户每天最多提交几次身份申请。审核要走人工，一天内反复改口只会淹掉审核队列，所以按天计窗口（键名与 RATE_LIMIT_RULES 的 specKey 逐字一致）。", 3, 1, 20, "次/天/用户"),
}

func (d definition) validate(v any) error {
	switch d.Kind {
	case "string":
		s, ok := v.(string)
		if !ok {
			return field(d.Label+" 必须是文本。", d.Key, "类型不合法")
		}
		if length(s) > 2000 {
			return field(d.Label+" 不能超过 2000 字。", d.Key, "过长")
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			return field(d.Label+" 必须是 true 或 false。", d.Key, "类型不合法")
		}
	case "integer":
		n, ok := integer(v)
		if !ok {
			return field(d.Label+" 必须是整数。", d.Key, "类型不合法")
		}
		if n < int64(*d.Min) {
			return field(fmt.Sprintf("%s 不能小于 %d%s。", d.Label, *d.Min, d.Unit), d.Key, fmt.Sprintf("最小 %d", *d.Min))
		}
		if n > int64(*d.Max) {
			return field(fmt.Sprintf("%s 不能大于 %d%s。", d.Label, *d.Max, d.Unit), d.Key, fmt.Sprintf("最大 %d", *d.Max))
		}
	}
	return nil
}
func effectiveSettings(db querier) (M, []string, []string, error) {
	rows, e := query(db, `SELECT key,value FROM site_settings ORDER BY key`)
	if e != nil {
		return nil, nil, nil, e
	}
	stored := M{}
	for _, r := range rows {
		var v any
		if json.Unmarshal([]byte(text(r["value"])), &v) == nil {
			stored[text(r["key"])] = v
		}
	}
	effective := M{}
	overridden := []string{}
	unknown := []string{}
	for _, d := range definitions {
		effective[d.Key] = d.Default
		if v, ok := stored[d.Key]; ok {
			overridden = append(overridden, d.Key)
			if d.validate(v) == nil {
				effective[d.Key] = v
			}
			delete(stored, d.Key)
		}
	}
	for k := range stored {
		unknown = append(unknown, k)
	}
	slices.Sort(unknown)
	return effective, overridden, unknown, nil
}
func settingsRead(r *request) (any, error) {
	effective, overridden, unknown, e := effectiveSettings(r.DB)
	if e != nil {
		return nil, e
	}
	history, e := query(r.DB, `SELECT r.id AS revisionId,r.revision_number AS revisionNumber,r.reason,r.changes,r.effective_snapshot AS snapshot,r.changed_by AS changedBy,r.created_at AS createdAt,u.nickname AS changedByName FROM configuration_revisions r LEFT JOIN users u ON u.id=r.changed_by ORDER BY r.revision_number DESC LIMIT 20`)
	if e != nil {
		return nil, e
	}
	for _, h := range history {
		for _, k := range []string{"snapshot", "changes"} {
			h[k] = json.RawMessage(text(h[k]))
		}
	}
	return M{"effective": effective, "definitions": definitions, "overriddenKeys": overridden, "unknownKeys": unknown, "history": history}, nil
}
func settingsUpdate(r *request) (any, error) {
	// Preserve the client's order in the list of applied changes and revision history.
	var body map[string]json.RawMessage
	if e := r.Bind(&body); e != nil {
		return nil, e
	}
	dec := json.NewDecoder(strings.NewReader(string(body["changes"])))
	if first, e := dec.Token(); e != nil || first != json.Delim('{') {
		return nil, field("changes 必须是\"键 → 值\"的对象。", "changes", "格式不合法")
	}
	var reason, key *string
	if json.Unmarshal(body["reason"], &reason) != nil || json.Unmarshal(body["requestKey"], &key) != nil || reason == nil || key == nil {
		return nil, &core.Error{Status: 400, Code: "input_invalid", Message: "缺少修改原因或请求标识。", Fields: []M{{"path": "reason", "message": "必填"}, {"path": "requestKey", "message": "必填"}}}
	}
	if trim(*reason) == "" {
		return nil, field("修改配置必须填原因。", "reason", "必填")
	}
	if trim(*key) == "" {
		return nil, field("缺少请求标识。", "request_key", "必填")
	}
	byKey := map[string]definition{}
	for _, d := range definitions {
		byKey[d.Key] = d
	}
	keys := []string{}
	changes := M{}
	for dec.More() {
		token, e := dec.Token()
		if e != nil {
			return nil, core.Invalid("请求体不是合法 JSON。")
		}
		k := text(token)
		if _, ok := byKey[k]; !ok {
			return nil, field("不认识的配置项："+k+"。", k, "不在可配置清单里")
		}
		var v any
		if dec.Decode(&v) != nil {
			return nil, field("配置值不合法。", k, "类型不合法")
		}
		if _, ok := changes[k]; !ok {
			keys = append(keys, k)
		}
		changes[k] = v
	}
	if len(keys) == 0 {
		return nil, field("没有要修改的项。", "changes", "不能为空")
	}
	return transaction(r, func(tx *sql.Tx) (any, error) {
		effective, _, _, e := effectiveSettings(tx)
		if e != nil {
			return nil, e
		}
		applied := []M{}
		for _, k := range keys {
			v := changes[k]
			if e = byKey[k].validate(v); e != nil {
				return nil, e
			}
			if v == effective[k] {
				continue
			}
			applied = append(applied, M{"key": k, "from": effective[k], "to": v})
			effective[k] = v
		}
		out := M{"revision_id": nil, "revision_number": nil, "changed": applied, "effective": effective}
		if len(applied) == 0 {
			return out, nil
		}
		snapshot, e := json.Marshal(effective)
		if e != nil {
			return nil, e
		}
		diff, e := json.Marshal(M{"changes": applied})
		if e != nil {
			return nil, e
		}
		id, now := core.ID(), core.Now()
		var n int
		e = tx.QueryRow(`INSERT INTO configuration_revisions(id,revision_number,definition_version,effective_snapshot,changes,reason,changed_by,created_at) VALUES(?,(SELECT coalesce(max(revision_number),0)+1 FROM configuration_revisions),1,?,?,?,?,?) RETURNING revision_number`, id, string(snapshot), string(diff), trim(*reason), r.UserID, now).Scan(&n)
		if e != nil {
			return nil, e
		}
		for _, item := range applied {
			v, e := json.Marshal(item["to"])
			if e != nil {
				return nil, e
			}
			_, e = tx.Exec(`INSERT INTO site_settings(key,value,changed_in_revision_id,updated_by,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,changed_in_revision_id=excluded.changed_in_revision_id,updated_by=excluded.updated_by,updated_at=excluded.updated_at`, item["key"], string(v), id, r.UserID, now)
			if e != nil {
				return nil, e
			}
		}
		out["revision_id"], out["revision_number"] = id, n
		return out, nil
	})
}
