package media

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"review/internal/catalog"
	"review/internal/core"
	"strings"
)

type entry struct {
	URL    string  `json:"url"`
	Source string  `json:"source"`
	Key    string  `json:"key"`
	Note   *string `json:"note"`
	Line   int     `json:"line"`
}

func problem(err error) string {
	var domain *core.Error
	if errors.As(err, &domain) {
		return domain.Message
	}
	return "检查或收录失败。"
}
func parseManifest(text string) ([]entry, []M, int) {
	entries := []entry{}
	problems := []M{}
	seen := map[string]int{}
	merged := 0
	csv, first := false, true
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		cells := strings.Split(line, ",")
		if first {
			first = false
			head := strings.TrimSpace(cells[0])
			if strings.EqualFold(head, "url") || head == "链接" {
				csv = true
				continue
			}
		}
		v := entry{Source: line, Line: i + 1}
		override := ""
		if csv {
			v.Source = strings.TrimSpace(cells[0])
			if len(cells) > 1 {
				override = strings.TrimSpace(cells[1])
			}
			if len(cells) > 2 {
				if note := strings.TrimSpace(cells[2]); note != "" {
					v.Note = &note
				}
			}
		}
		owner, repo, dir, err := catalog.ParseImportURL(v.Source)
		if err != nil {
			problems = append(problems, M{"line": v.Line, "message": problem(err)})
			continue
		}
		v.URL = v.Source
		if override != "" {
			sub := strings.Trim(override, "/")
			if sub == "" {
				sub = "."
			}
			if sub != dir {
				v.URL = "https://github.com/" + owner + "/" + repo + "/tree/HEAD/" + sub
				_, _, dir, err = catalog.ParseImportURL(v.URL)
				if err != nil || strings.ContainsAny(sub, "?#\\") || strings.Contains("/"+sub+"/", "/../") {
					problems = append(problems, M{"line": v.Line, "message": "子路径不合法。"})
					continue
				}
			}
		}
		v.Key = strings.ToLower(owner+"/"+repo) + "/" + dir
		if previous, exists := seen[v.Key]; exists {
			merged++
			problems = append(problems, M{"line": v.Line, "message": fmt.Sprintf("与第 %d 行指向同一仓库与子路径，已合并", previous)})
			continue
		}
		seen[v.Key] = v.Line
		entries = append(entries, v)
	}
	return entries, problems, merged
}
func createAdmin(r *core.Request) (any, error) {
	var b struct{ Manifest, Mode, RequestKey string }
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	if strings.TrimSpace(b.RequestKey) == "" {
		return nil, core.Invalid("缺少请求标识。")
	}
	if b.Mode != "apply" && b.Mode != "dry_run" {
		return nil, core.Invalid("模式只能是预演或导入。")
	}
	entries, problems, merged := parseManifest(b.Manifest)
	if len(entries) == 0 {
		fields := []M{}
		for _, p := range problems {
			fields = append(fields, M{"path": "manifest", "message": fmt.Sprintf("第 %d 行：%s", p["line"], p["message"])})
		}
		return nil, &core.Error{Status: 400, Code: "input_invalid", Message: "清单里没有可用条目。", Fields: fields}
	}
	var id string
	err := core.Transaction(r, func(tx *sql.Tx) error {
		var fresh bool
		var e error
		id, fresh, e = batch(tx, r, "plugin_import", b.Mode, b.RequestKey, core.Digest(b.Manifest), M{"entries": len(entries), "merged": merged, "problems": problems})
		if e != nil || !fresh {
			return e
		}
		for pos, v := range entries {
			if _, e = newItem(tx, id, v.Key, pos, v); e != nil {
				return e
			}
		}
		return record(tx, r, id, "plugin.import.batch", r.UserID+":"+b.RequestKey, "管理员启动插件清单批量导入", M{"mode": b.Mode, "entries": len(entries)}, M{"merged_duplicates": merged, "problems": len(problems)})
	})
	if err != nil {
		return nil, err
	}
	return r.JSON(201, M{"batchId": id, "entries": len(entries), "problems": problems, "mergedDuplicates": merged})
}

type adminItem struct {
	id, key, raw string
	version      int
}

type importRunner func(raw, key string, dry bool) (string, string, error)

func (it adminItem) process(r *core.Request, batch string, dry bool, probe importRunner) (string, string, error) {
	owner, repo, dir, err := catalog.ParseImportURL(it.raw)
	if err != nil {
		return "", "", err
	}
	var existing string
	err = r.DB.QueryRow(`SELECT p.id FROM plugins p JOIN repositories repo ON repo.id=p.repository_id WHERE lower(repo.full_name)=lower(?) AND p.plugin_path=?`, owner+"/"+repo, dir).Scan(&existing)
	if err == nil {
		return existing, "已存在：关联到既有插件", nil
	}
	if err != sql.ErrNoRows {
		return "", "", err
	}
	return probe(it.raw, "import:"+batch+":"+it.key, dry)
}
func run(r *core.Request) (any, error) {
	var b struct{ ItemID string }
	if err := r.Bind(&b); err != nil {
		return nil, err
	}
	b.ItemID = strings.TrimSpace(b.ItemID)
	batch := r.Param("batchId")
	var mode string
	err := r.DB.QueryRow(`SELECT mode FROM batch_jobs WHERE id=? AND batch_type='plugin_import'`, batch).Scan(&mode)
	if err == sql.ErrNoRows {
		return nil, core.Missing()
	}
	if err != nil {
		return nil, err
	}
	limit, budget := 12, 58
	if strings.TrimSpace(os.Getenv("GITHUB_TOKEN")) != "" {
		limit, budget = 30, 400
	}
	probe := catalog.NewImportRunner(r, budget)
	exhausted := false
	rows, err := r.DB.Query(`SELECT id,item_key,coalesce(json_extract(input_metadata,'$.url'),''),state_version FROM batch_job_items WHERE batch_id=? AND ((?='' AND processing_state='pending') OR id=?) ORDER BY position,id LIMIT ?`, batch, b.ItemID, b.ItemID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []adminItem
	for rows.Next() {
		var it adminItem
		if err = rows.Scan(&it.id, &it.key, &it.raw, &it.version); err != nil {
			return nil, err
		}
		targets = append(targets, it)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	done, failed, pending := 0, 0, 0
	for _, it := range targets {
		plugin, msg, e := it.process(r, batch, mode == "dry_run", probe)
		state := "done"
		var domain *core.Error
		if errors.As(e, &domain) && domain.Code == "budget_exhausted" {
			exhausted = true
			state = "pending"
			msg = "本轮请求预算已用尽，留待下一轮"
		} else if e != nil {
			if r.R.Context().Err() != nil {
				return nil, r.R.Context().Err()
			}
			state = "failed"
			msg = problem(e)
		} else if mode == "apply" && plugin == "" {
			state = "failed"
			msg = "插件未入库。"
		}
		res, e := r.DB.Exec(`UPDATE batch_job_items SET processing_state=?,plugin_id=NULLIF(?,''),issues=?,state_version=state_version+1,updated_at=? WHERE id=? AND state_version=?`, state, plugin, encoded([]string{msg}), core.Now(), it.id, it.version)
		if e != nil {
			return nil, e
		}
		if exhausted {
			break
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		if state == "failed" {
			failed++
		} else {
			done++
		}
	}
	if err = r.DB.QueryRow(`SELECT count(*) FROM batch_job_items WHERE batch_id=? AND processing_state='pending'`, batch).Scan(&pending); err != nil {
		return nil, err
	}
	result := M{"done": done, "failed": failed, "pending": pending}
	if len(targets) > 0 {
		err = core.Transaction(r, func(tx *sql.Tx) error {
			return record(tx, r, batch, "plugin.import.run", "import_run:"+batch+":"+core.ID(), "管理员运行批量导入", M{"mode": mode, "targets": len(targets)}, result)
		})
	}
	result["processed"] = done + failed
	result["budgetExhausted"] = exhausted
	return result, err
}
