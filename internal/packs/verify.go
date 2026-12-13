package packs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"review/internal/core"
)

// External verification is opt-in. An unreachable source is not evidence that
// a package exists or does not exist; leave a pending check for manual review.
type verifier struct {
	client *http.Client
	slots  chan struct{}
}

func newVerifier() *verifier {
	v := &verifier{slots: make(chan struct{}, 4)}
	if os.Getenv("REVIEW_PACK_VERIFY_ONLINE") == "1" {
		v.client = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return v
}

// Resume work left between the submission commit and verification writeback.
// Results are guarded by the latest check IDs, even across multiple instances.
func (v *verifier) resume(db *sql.DB) {
	jobs, err := rows(db, `SELECT id FROM plugin_pack_releases WHERE review_status='pending' AND auto_check_result='verifying' ORDER BY submitted_at,id`)
	if err != nil {
		slog.Error("pack verification recovery failed", "error", err)
		return
	}
	if len(jobs) > 0 {
		go func() {
			for _, job := range jobs {
				v.launch(db, text(job["id"]))
			}
		}()
	}
}

func (v *verifier) start(db *sql.DB, id string) {
	go v.launch(db, id)
}
func (v *verifier) launch(db *sql.DB, id string) {
	v.slots <- struct{}{}
	go func() {
		defer func() { <-v.slots }()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if e := v.run(ctx, db, id); e != nil {
			slog.Error("pack verification not committed", "release", id, "error", e)
		}
	}()
}
func (v *verifier) get(ctx context.Context, endpoint string, dst any) int {
	if v.client == nil {
		return 0
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if e != nil {
		return 0
	}
	if req.URL.Host == "api.github.com" {
		req.Header.Set("Accept", "application/vnd.github+json")
	} else {
		req.Header.Set("Accept", "application/vnd.npm.install-v1+json")
	}
	response, e := v.client.Do(req)
	if e != nil {
		return 0
	}
	defer response.Body.Close()
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		if dst != nil && json.NewDecoder(io.LimitReader(response.Body, 16<<20)).Decode(dst) != nil {
			return 0
		}
		return 200
	}
	return response.StatusCode
}
func (v *verifier) check(ctx context.Context, t M) (string, string) {
	if t == nil {
		return "failed", "安装目标格式不合法。"
	}
	if t["kind"] == "npm" {
		name, ver := text(t["packageName"]), text(t["version"])
		var meta struct {
			Versions map[string]json.RawMessage `json:"versions"`
		}
		code := v.get(ctx, "https://registry.npmjs.org/"+url.PathEscape(name), &meta)
		if code == 0 {
			return "pending", "无法访问 npm registry，转人工核验。"
		}
		if code != 200 {
			return "failed", fmt.Sprintf("npm registry 返回 %d，无法确认包存在", code)
		}
		if _, ok := meta.Versions[ver]; !ok {
			return "failed", fmt.Sprintf("npm 包 %s 没有版本 %s", name, ver)
		}
		return "ok", "npm " + name + "@" + ver + " 存在"
	}
	base := "https://api.github.com/repos/" + text(t["repository"])
	commit, path := text(t["commit"]), text(t["pluginPath"])
	code := v.get(ctx, base+"/commits/"+commit, nil)
	if code == 0 {
		return "pending", "无法访问 GitHub，转人工核验。"
	}
	if code != 200 {
		return "failed", fmt.Sprintf("GitHub 提交不存在或不可访问（%d）", code)
	}
	detail := "GitHub 提交存在"
	if path != "" && path != "." {
		encoded := (&url.URL{Path: path}).EscapedPath()
		if v.get(ctx, base+"/contents/"+encoded+"?ref="+commit, nil) != 200 {
			detail += "（子路径 " + path + " 未核验通过，不阻塞）"
		}
	}
	return "ok", detail
}

const latestChecks = `SELECT c.id,c.target_fingerprint AS digest,i.install_target AS raw,c.state,c.detail
 FROM plugin_install_checks c JOIN plugin_pack_release_items i ON i.id=c.release_item_id
 JOIN plugin_pack_releases l ON l.id=i.release_id
 WHERE l.id=? AND l.review_status='pending' AND l.auto_check_result='verifying'
 AND c.check_sequence=(SELECT max(check_sequence) FROM plugin_install_checks WHERE release_item_id=i.id) ORDER BY i.position`

// Do all I/O outside the transaction. A re-submission, edit, deletion, or
// manual decision while the request was in flight invalidates the result.
func (v *verifier) run(ctx context.Context, db *sql.DB, id string) error {
	pending, e := rows(db, latestChecks, id)
	if e != nil {
		return e
	}
	if len(pending) == 0 {
		return nil
	}
	for _, item := range pending {
		if item["state"] != "pending" {
			continue
		}
		raw := text(item["raw"])
		if raw == "" {
			item["state"], item["detail"] = "skipped", "无安装目标。"
			continue
		}
		if item["digest"] != core.Digest(raw) {
			return errors.New("pack item fingerprint changed")
		}
		item["state"], item["detail"] = v.check(ctx, target(decodeMap(raw)))
	}
	tx, e := db.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	x, e := lookup(tx, id)
	if e != nil {
		var domain *core.Error
		if errors.As(e, &domain) && domain.Status == 404 {
			return nil
		}
		return e
	}
	if x.status != "pending" || x.auto != "verifying" {
		return nil
	}
	current, e := rows(tx, latestChecks, id)
	if e != nil {
		return e
	}
	if len(current) != len(pending) {
		return nil
	}
	now := core.Now()
	failed := ""
	manual := false
	for i, item := range pending {
		if current[i]["id"] != item["id"] || current[i]["raw"] != item["raw"] {
			return nil
		}
		if current[i]["state"] == "pending" {
			if _, e = tx.Exec(`UPDATE plugin_install_checks SET state=?,detail=?,completed_at=? WHERE id=? AND state='pending'`, item["state"], item["detail"], now, item["id"]); e != nil {
				return e
			}
		} else {
			item = current[i]
		}
		switch item["state"] {
		case "failed":
			failed = fallback(text(item["detail"]), "无法确认安装目标")
		case "pending":
			manual = true
		}
	}
	suffix := id + ":" + text(pending[0]["id"])
	var key, detail string
	switch {
	case failed != "":
		key = "pack_verify_failed:" + suffix
		detail = "你的整合包版本未通过安装资料核验：" + failed + "。请修正安装目标后重新提交。"
		_, e = tx.Exec(`UPDATE plugin_pack_releases SET review_status='rejected',auto_check_result='needs_info',review_note=? WHERE id=?`, "安装资料核验未通过："+failed, id)
	case manual:
		key = "pack_verify_manual:" + suffix
		detail = "你的整合包版本部分安装资料未能自动核验，已转为人工审核，请耐心等待。"
		_, e = tx.Exec(`UPDATE plugin_pack_releases SET auto_check_result='manual',review_note=? WHERE id=?`, strings.TrimSpace(detail), id)
	default:
		var n int
		n, e = publish(tx, x)
		key = "pack_verified_published:" + id
		detail = fmt.Sprintf("你的整合包版本安装资料核验通过，已发布（第 %d 版）。", n)
	}
	if e != nil {
		return e
	}
	if e = notify(tx, x, systemID, key, detail); e != nil {
		return e
	}
	return tx.Commit()
}
