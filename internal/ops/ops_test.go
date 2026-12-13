package ops

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"review/internal/core"
)

func setup(t *testing.T) *core.App {
	t.Helper()
	a := core.TestApp(t)
	a.MediaDir = t.TempDir()
	t.Setenv("BACKUP_ROOT", filepath.Join(t.TempDir(), "恢复点 '1'"))
	t.Setenv("BACKUP_KEEP", "")
	t.Setenv("DSH_REVIEW_HEALTH_TOKEN", "")
	for _, role := range []string{"admin", "user"} {
		_, err := a.DB.Exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',1,1)`, role, role, role)
		if err != nil {
			t.Fatal(err)
		}
		expires := core.Now() + 3600000
		_, err = a.DB.Exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,1,?,?,1,1)`, role, role, core.Digest(role), expires, expires)
		if err != nil {
			t.Fatal(err)
		}
	}
	Register(a)
	return a
}

func request(t *testing.T, a *core.App, method, endpoint, role, token string, status int) core.M {
	t.Helper()
	r := httptest.NewRequest(method, "/api/"+endpoint, nil)
	if role != "" {
		r.AddCookie(&http.Cookie{Name: a.CookieName(), Value: role})
	}
	r.Header.Set("X-Health-Token", token)
	w := httptest.NewRecorder()
	a.ServeHTTP(w, r)
	var result core.M
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != status {
		t.Fatalf("%s: %d %s %v", endpoint, w.Code, w.Body, err)
	}
	if strings.HasPrefix(endpoint, "health") {
		if len(result) != 2 || result["ok"] != true || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(w.Body)
		}
	} else if result["request_id"] == nil || result["ok"] != (status < 400) {
		t.Fatal(w.Body)
	}
	data, _ := result["data"].(map[string]any)
	return data
}

func TestHealth(t *testing.T) {
	a := setup(t)
	const token = "test-health-token-123"
	for _, tc := range []struct{ q, want, sent string }{
		{"?detail=1", "", ""}, {"?detail=1", "short", "short"}, {"?detail=1", token, "wrong"}, {"", token, token},
	} {
		t.Setenv("DSH_REVIEW_HEALTH_TOKEN", tc.want)
		d := request(t, a, "GET", "health"+tc.q, "", tc.sent, 200)
		if len(d) != 3 || d["status"] != "ok" || d["schema_version"] == nil || d["checked_at"] == nil {
			t.Fatal(d)
		}
	}
	d := request(t, a, "GET", "health?detail=1&worker=1", "", token, 503)
	if d["status"] != "fail" || d["worker"].(core.M)["state"] != "missing" || d["disk"].(core.M)["ok"] != true || len(d["checks"].([]any)) != 6 {
		t.Fatal(d)
	}
	if _, err := a.DB.Exec(`INSERT INTO runtime_heartbeats(name,started_at,beat_at) VALUES('worker',1,?)`, core.Now()); err != nil {
		t.Fatal(err)
	}
	request(t, a, "GET", "health?worker=1", "", "", 200)
	for age, state := range map[int64]string{29999: "ok", 30000: "stale", 119999: "stale", 120000: "dead"} {
		if heartbeat(age) != state {
			t.Fatal(age)
		}
	}
	if _, err := a.DB.Exec(`DROP TABLE runtime_heartbeats`); err != nil {
		t.Fatal(err)
	}
	request(t, a, "GET", "health", "", "", 503)
	d = request(t, a, "GET", "admin/health", "admin", "", 200)
	if d["status"] != "fail" || d["checks"] == nil {
		t.Fatal(d)
	}
	if err := a.DB.Close(); err != nil {
		t.Fatal(err)
	}
	request(t, a, "GET", "health", "", "", 503)
}

func TestAdminRoutes(t *testing.T) {
	a := setup(t)
	for _, tc := range []struct{ method, endpoint string }{{"GET", "admin/health"}, {"GET", "admin/backups"}, {"POST", "admin/backups"}} {
		request(t, a, tc.method, tc.endpoint, "", "", 401)
		request(t, a, tc.method, tc.endpoint, "user", "", 403)
	}
	const endpoint = "admin/backups"
	d := request(t, a, "GET", endpoint, "admin", "", 200)
	if len(d["backups"].([]any)) != 0 || d["lastBackupAt"] != nil || d["keep"] != float64(14) || d["backupRoot"] != os.Getenv("BACKUP_ROOT") {
		t.Fatal(d)
	}
	func() {
		running.Lock()
		defer running.Unlock()
		request(t, a, "POST", endpoint, "admin", "", 409)
	}()
	created := request(t, a, "POST", endpoint, "admin", "", 201)
	if created["ok"] != true || !strings.HasSuffix(created["dir"].(string), "-manual") || created["durationMs"] == nil || created["counts"].(core.M)["users"] != float64(2) {
		t.Fatal(created)
	}
	d = request(t, a, "GET", endpoint, "admin", "", 200)
	first := d["backups"].([]any)[0].(core.M)
	if d["lastBackupAt"] != created["createdAt"] || first["hasMedia"] != true || first["label"] != "manual" || first["integrityOk"] != true || len(first) != 10 {
		t.Fatal(d)
	}
	if _, err := a.DB.Exec(`UPDATE users SET role='user' WHERE id='admin'`); err != nil {
		t.Fatal(err)
	}
	request(t, a, "POST", endpoint, "admin", "", 403)
}

func TestRecoveryPoint(t *testing.T) {
	a := setup(t)
	t.Setenv("BACKUP_KEEP", "1")
	const data = "binary\x00media"
	const key = "attachments/a/display"
	path := filepath.Join(a.MediaDir, key)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(`INSERT INTO attachments(id,uploaded_by,original_filename,processing_state,created_at,ready_at) VALUES('a','admin','x','ready',1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(`INSERT INTO attachment_files(id,attachment_id,variant_key,variant_role,mime_type,byte_size,width,height,content_hash,processing_state,created_at) VALUES('f','a','display','display','image/webp',?,1,1,?,'ready',1)`, len(data), core.Digest(data)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DB.Exec(`INSERT INTO attachment_blobs(id,file_id,storage_key,byte_size,content_hash,verified_at,created_at) VALUES('b','f',?,?,?,1,1)`, key, len(data), core.Digest(data)); err != nil {
		t.Fatal(err)
	}
	root := os.Getenv("BACKUP_ROOT")
	dir, err := Backup(a.DB, a.MediaDir, root)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var m core.M
	if err := json.Unmarshal(read("manifest.json"), &m); err != nil {
		t.Fatal(err)
	}
	if m["label"] != "auto" || m["dirName"] != filepath.Base(dir) || m["integrity"] != "ok" || m["countsMatch"] != true || m["dbSha256"] != core.Digest(string(read("app.sqlite"))) {
		t.Fatal(m)
	}
	// Reopen a standalone restored database without access to the source WAL.
	restore := filepath.Join(t.TempDir(), "restored.sqlite")
	if err := os.WriteFile(restore, read("app.sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := core.Open(restore)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var digest string
	if err := db.QueryRow(`SELECT content_hash FROM attachment_blobs WHERE storage_key=?`, key).Scan(&digest); err != nil || digest != core.Digest(data) {
		t.Fatal(digest, err)
	}
	archive := string(read("media.tar.gz"))
	if m["media"].(core.M)["sha256"] != core.Digest(archive) {
		t.Fatal(m)
	}
	gz, err := gzip.NewReader(strings.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Name == key {
			buf, err := io.ReadAll(tr)
			if err != nil || string(buf) != data {
				t.Fatal(err, string(buf))
			}
			found = true
		}
	}
	if !found {
		t.Fatal("missing archived media")
	}
	if err := os.WriteFile(path, []byte(strings.Repeat("X", len(data))), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(a.DB, a.MediaDir, root); err == nil {
		t.Fatal("published corrupt media")
	}
	if _, err := Backup(a.DB, t.TempDir(), root); err == nil {
		t.Fatal("published missing media")
	}
	if _, err := Backup(a.DB, a.MediaDir, filepath.Join(a.MediaDir, "unsafe")); err == nil {
		t.Fatal("recursive backup")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(dir) {
		t.Fatal(entries, err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	newDir, err := Backup(a.DB, a.MediaDir, root)
	if err != nil {
		t.Fatal(err)
	}
	entries, err = os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(newDir) || newDir == dir {
		t.Fatal(entries, err)
	}
}
