package core

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func TestMigrations(t *testing.T) {
	a := TestApp(t)
	if e := Migrate(a.DB); e != nil {
		t.Fatal(e)
	}
	var n int
	if e := a.DB.QueryRow("SELECT count(*) FROM schema_migrations").Scan(&n); e != nil || n != 39 {
		t.Fatal(n, e)
	}
	for _, sqlText := range []string{`CREATE TABLE should_rollback(id); INVALID SQL;`, `-- dsh:migration-transaction=off
PRAGMA foreign_keys = OFF;
BEGIN;
CREATE TABLE should_rollback(id);
INVALID SQL;
COMMIT;
PRAGMA foreign_keys = ON;
`} {
		if err := migrate(a.DB, fstest.MapFS{"9999_test.sql": {Data: []byte(sqlText)}}); err == nil {
			t.Fatal("expected migration error")
		}
		if e := a.DB.QueryRow("SELECT count(*) FROM sqlite_master WHERE name='should_rollback'").Scan(&n); e != nil || n != 0 {
			t.Fatal(n, e)
		}
		if e := a.DB.QueryRow("PRAGMA foreign_keys").Scan(&n); e != nil || n != 1 {
			t.Fatal(n, e)
		}
	}
}
func TestGuard(t *testing.T) {
	a := TestApp(t)
	f := func(r *Request) (any, error) { var body M; return &body, r.Bind(&body) }
	a.Handle("POST /api/forum/test", User, f)
	a.Handle("POST /api/check", Public, f)
	for _, c := range []struct {
		path, body, origin string
		status             int
	}{{"forum/test", "X", "", 401}, {"check", "{\"key\":1}", "", 200}, {"check", "{} {}", "", 400}, {"check", "{}", "https://other.invalid", 403}} {
		r := httptest.NewRequest("POST", "http://example.test/api/"+c.path, strings.NewReader(c.body))
		r.Header.Set("Origin", c.origin)
		r.Header.Set("X-Request-Id", "req-7")
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		var out M
		err := json.Unmarshal(w.Body.Bytes(), &out)
		if err != nil || out["request_id"] != "req-7" || w.Code != c.status || w.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatal(c, w.Code, w.Body, err)
		}
	}
	if _, e := a.DB.Exec(`INSERT INTO configuration_revisions VALUES ('rev1',1,1,'{}','{}','test',NULL,1); INSERT INTO site_settings(key,value,changed_in_revision_id,updated_at) VALUES ('forum.enabled','false','rev1',1)`); e != nil {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest("POST", "/api/forum/test", nil))
	if w.Code != 404 {
		t.Fatal(w.Code)
	}
}
