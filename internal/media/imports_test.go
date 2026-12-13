package media

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const author = "/api/imports/author"

func decl(path, kind string, b []byte) M {
	return M{"path": path, "kind": kind, "sha256": digest(b), "byteSize": len(b)}
}
func (f fixture) create(key string, files ...M) (string, map[string]string) {
	f.Helper()
	res := f.call(201, "alice", "POST", author, M{"requestKey": key, "inputs": files})
	url := author + "/" + res["batchId"].(string)
	view := f.call(200, "alice", "GET", url, nil)
	ids := map[string]string{}
	for _, raw := range view["inputs"].([]any) {
		row := raw.(M)
		ids[row["path"].(string)] = row["inputId"].(string)
	}
	return url, ids
}
func (f fixture) part(status int, url, id, attempt string, offset int, b []byte) M {
	f.Helper()
	return f.call(status, "alice", "POST", url+"/chunk", M{"inputId": id, "attemptId": attempt, "offset": offset, "base64": b})
}
func (f fixture) finishFile(url, id, attempt string) M {
	f.Helper()
	return f.call(200, "alice", "POST", url+"/finish", M{"inputId": id, "attemptId": attempt})
}
func TestResumeAndFinalize(t *testing.T) {
	f := setup(t)
	md := []byte("# 带图评测\n\n![图](images/a.png)\n\n`![](images/a.png)`\n\n![其他](missing.png)")
	other := []byte("## 第二篇")
	pic := sample(t, "png", 24)
	files := []M{decl("set/a.md", "markdown", md), decl("set/b.md", "markdown", other), decl("set/images/a.png", "image", pic)}
	url, ids := f.create("set", files...)
	if len(ids) != 3 {
		t.Fatal(ids)
	}
	same, _ := f.create("set", files...)
	if same != url {
		t.Fatal("not idempotent")
	}
	f.call(403, "bob", "GET", url, nil)
	f.call(401, "", "POST", url+"/chunk", []byte("{"))
	id := ids["a.md"]
	first := f.part(200, url, id, "", 0, md[:4])["attemptId"].(string)
	if v := f.part(409, url, id, first, 0, md[:4]); v["context"].(M)["received"] != 4.0 {
		t.Fatal(v)
	}
	f.part(409, url, id, "", 4, md[4:])
	f.call(409, "alice", "POST", url+"/finish", M{"inputId": id, "attemptId": first})
	f.exec(`UPDATE batch_input_upload_attempts SET lease_expires_at=1 WHERE id=?`, first)
	f.part(409, url, id, first, 4, md[4:])
	next := f.part(200, url, id, "", 4, md[4:])["attemptId"].(string)
	if next == first {
		t.Fatal("attempt was not renewed")
	}
	if v := f.finishFile(url, id, next); v["uploadState"] != "ready" {
		t.Fatal(v)
	}
	f.finishFile(url, id, next)
	f.count(1, `SELECT count(*) FROM batch_input_upload_attempts WHERE result='expired'`)
	imgID := ids["images/a.png"]
	f.finishFile(url, imgID, f.part(200, url, imgID, "", 0, pic)["attemptId"].(string))
	v := f.call(200, "alice", "POST", url+"/finalize", nil)
	if v["created"] != 1.0 || v["skipped"] != 1.0 || v["failed"] != 0.0 {
		t.Fatal(v)
	}
	var body string
	if err := f.DB.QueryRow(`SELECT payload FROM content_drafts WHERE draft_type='review'`).Scan(&body); err != nil || !strings.Contains(body, "带图评测") || !strings.Contains(body, "![图](/media/") || !strings.Contains(body, "`![](images/a.png)`") {
		t.Fatal(body, err)
	}
	f.count(1, `SELECT count(*) FROM batch_item_input_links WHERE usage='referenced_image'`)
	second := ids["b.md"]
	f.finishFile(url, second, f.part(200, url, second, "", 0, other)["attemptId"].(string))
	v = f.call(200, "alice", "POST", url+"/finalize", nil)
	if v["created"] != 1.0 {
		t.Fatal(v)
	}
	f.call(200, "alice", "POST", url+"/finalize", nil)
	f.count(2, `SELECT COUNT(DISTINCT draft_id) FROM batch_job_items`)
	f.count(2, `SELECT COUNT(*) FROM reviews WHERE published_revision_id IS NULL`)
	f.count(2, `SELECT COUNT(*) FROM draft_save_receipts`)
	f.count(0, `SELECT COUNT(*) FROM pragma_foreign_key_check`)
}
func TestChunkIntegrityAndScope(t *testing.T) {
	f := setup(t)
	md := []byte("expected")
	url, ids := f.create("a", decl("a.md", "markdown", md))
	other, more := f.create("b", decl("b.md", "markdown", md))
	id := ids["a.md"]
	f.call(400, "alice", "POST", url+"/chunk", M{"inputId": id, "offset": 0, "base64": []int{1, 2, 3}})
	f.part(404, other, id, "", 0, md)
	attempt := f.part(200, url, id, "", 0, []byte("mismatch"))["attemptId"].(string)
	v := f.finishFile(url, id, attempt)
	if v["uploadState"] != "failed" {
		t.Fatal(v)
	}
	f.count(1, `SELECT count(*) FROM batch_input_upload_attempts WHERE error_code='digest_mismatch'`)
	id = more["b.md"]
	attempt = f.part(200, other, id, "", 0, md)["attemptId"].(string)
	dest := filepath.Join(f.MediaDir, keyFor(strings.TrimPrefix(other, author+"/"), id, 0))
	if err := os.WriteFile(dest, []byte("short"), 0600); err != nil {
		t.Fatal(err)
	}
	v = f.finishFile(other, id, attempt)
	if v["uploadState"] != "failed" {
		t.Fatal(v)
	}
	f.count(1, `SELECT count(*) FROM batch_input_upload_attempts WHERE error_code='chunk_missing'`)
	large := bytes.Repeat([]byte("x"), maxChunk)
	url, ids = f.create("large", decl("a.md", "markdown", md), decl("b.png", "image", large))
	v = f.part(200, url, ids["b.png"], "", 0, large)
	if v["received"] != float64(maxChunk) {
		t.Fatal(v)
	}
}

type mockTransport func(*http.Request) (*http.Response, error)

func (m mockTransport) RoundTrip(req *http.Request) (*http.Response, error) { return m(req) }
func mockCatalog(t *testing.T, reply func(string) (int, M)) {
	t.Helper()
	previous := http.DefaultTransport
	http.DefaultTransport = mockTransport(func(req *http.Request) (*http.Response, error) {
		status, data := reply(req.URL.Path)
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(encoded(data)))}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("DSH_REVIEW_CATALOG_OFFLINE", "")
}
func TestAdminImport(t *testing.T) {
	f := setup(t)
	const base = "/api/admin/imports"
	const csv = "url,path,note\nhttps://github.com/Example/demo,plug,one\nhttps://github.com/example/DEMO/tree/main/plug,,duplicate\nnot a url\nhttps://github.com/Example/demo,other,bad"
	f.call(403, "alice", "POST", base, []byte("{"))
	f.call(400, "admin", "POST", base, M{"mode": "apply", "requestKey": "bad", "manifest": "invalid"})
	calls := 0
	valid := false
	mockCatalog(t, func(p string) (int, M) {
		calls++
		switch {
		case p == "/repos/Example/demo":
			return 200, M{"id": 452, "full_name": "Example/demo", "html_url": "https://github.com/Example/demo"}
		case strings.HasSuffix(p, "/package.json"):
			if !valid && strings.Contains(p, "/other/") {
				return 404, nil
			}
			return 200, M{"content": base64.StdEncoding.EncodeToString([]byte(`{"name":"example","dsh":{"bundle":"dsh.yml"}}`))}
		case strings.HasSuffix(p, "/dsh.yml"):
			return 200, M{"type": "file"}
		default:
			t.Fatal(p)
			return 404, nil
		}
	})
	create := func(mode, key string) string {
		v := f.call(201, "admin", "POST", base, M{"mode": mode, "requestKey": key, "manifest": csv})
		if v["entries"] != 2.0 || v["mergedDuplicates"] != 1.0 || len(v["problems"].([]any)) != 2 {
			t.Fatal(v)
		}
		return base + "/" + v["batchId"].(string) + "/run"
	}
	dry := create("dry_run", "dry")
	v := f.call(200, "admin", "POST", dry, M{})
	if v["done"] != 1.0 || v["failed"] != 1.0 {
		t.Fatal(v)
	}
	f.count(0, `SELECT COUNT(*) FROM plugins`)
	apply := create("apply", "apply")
	v = f.call(200, "admin", "POST", apply, M{})
	if v["done"] != 1.0 || v["failed"] != 1.0 {
		t.Fatal(v)
	}
	f.count(1, `SELECT COUNT(*) FROM plugins`)
	v = f.call(200, "admin", "POST", apply, M{})
	if v["processed"] != 0.0 {
		t.Fatal(v)
	}
	var itemID string
	if err := f.DB.QueryRow(`SELECT i.id FROM batch_job_items i JOIN batch_jobs j ON i.batch_id=j.id WHERE j.mode='apply' AND i.processing_state='failed'`).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	valid = true
	v = f.call(200, "admin", "POST", apply, M{"itemId": itemID})
	if v["done"] != 1.0 {
		t.Fatal(v)
	}
	f.count(2, `SELECT COUNT(*) FROM plugins`)
	before := calls
	v = f.call(200, "admin", "POST", create("apply", "again"), M{})
	if calls != before || v["done"] != 2.0 {
		t.Fatal(calls, v)
	}
}
func TestAdminBudget(t *testing.T) {
	f := setup(t)
	calls := 0
	mockCatalog(t, func(p string) (int, M) {
		calls++
		switch {
		case strings.Contains(p, "/git/trees/"):
			tree := []M{}
			for i := 0; i < 12; i++ {
				tree = append(tree, M{"type": "blob", "path": fmt.Sprintf("p%d/package.json", i)})
			}
			return 200, M{"tree": tree}
		case strings.HasSuffix(p, "/package.json"):
			return 404, nil
		default:
			return 200, M{"id": 1, "full_name": "test/foo", "html_url": "https://github.com/test/foo"}
		}
	})
	var lines []string
	for i := 0; i < 12; i++ {
		lines = append(lines, fmt.Sprintf("https://github.com/test/repo%d", i))
	}
	v := f.call(201, "admin", "POST", "/api/admin/imports", M{"manifest": strings.Join(lines, "\n"), "requestKey": "budget", "mode": "apply"})
	url := "/api/admin/imports/" + v["batchId"].(string) + "/run"
	v = f.call(200, "admin", "POST", url, M{})
	if calls != 58 || v["budgetExhausted"] != true || v["pending"] == 0.0 {
		t.Fatal(calls, v)
	}
}
