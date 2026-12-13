package packs

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"review/internal/core"
)

func TestConcurrentSubmitAndToggle(t *testing.T) {
	f := setup(t)
	_, release := f.draft(input())
	parallel := func(action, key string) map[int]int {
		const workers = 8
		gate := make(chan struct{})
		responses := make(chan int, workers)
		for range workers {
			go func() {
				r := httptest.NewRequest("POST", "/api/"+release+"/"+action, nil)
				r.AddCookie(&http.Cookie{Name: f.app.CookieName(), Value: "owner"})
				r.Header.Set("Idempotency-Key", key)
				w := httptest.NewRecorder()
				<-gate
				f.app.ServeHTTP(w, r)
				responses <- w.Code
			}()
		}
		close(gate)
		counts := map[int]int{}
		for range workers {
			counts[<-responses]++
		}
		return counts
	}
	if got := parallel("submit", ""); got[200] != 1 || got[409] != 7 {
		t.Fatal(got)
	}
	if got := parallel("helpful", "vote"); got[200] != 8 {
		t.Fatal(got)
	}
	f.count(1, `SELECT last_release_number FROM plugin_packs`)
	f.count(1, `SELECT count(*) FROM plugin_install_checks`)
	f.count(1, `SELECT count(*) FROM pack_release_helpful_votes`)
	f.count(1, `SELECT count(*) FROM operation_records WHERE action_type='pack.request'`)
}

func TestRecoverIncompleteVerification(t *testing.T) {
	f := setup(t)
	b := input()
	b["items"] = []any{plugin("one", M{"kind": "npm", "packageName": "name", "version": "1.0.0"})}
	_, l := f.draft(b)
	id := strings.TrimPrefix(l, "pack-releases/")
	req := httptest.NewRequest("POST", "/", nil)
	req.SetPathValue("releaseId", id)
	r := &request{DB: f.app.DB, R: req, UserID: "owner"}
	if err := core.Transaction(r, func(tx *sql.Tx) error { _, e := submit(r, tx, nil); return e }); err != nil {
		t.Fatal(err)
	}
	called := make(chan struct{}, 1)
	v := newVerifier()
	v.slots = make(chan struct{}, 1)
	v.client = &http.Client{Transport: fakeTransport(func(*http.Request) (*http.Response, error) {
		called <- struct{}{}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"versions":{"1.0.0":{}}}`))}, nil
	})}
	v.resume(f.app.DB)
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not pick up unfinished check")
	}
	select {
	case v.slots <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("recovery did not commit")
	}
	if err := v.run(t.Context(), f.app.DB, id); err != nil {
		t.Fatal(err)
	}
	if len(called) != 0 {
		t.Fatal("already published release was rechecked")
	}
	f.count(1, `SELECT last_release_number FROM plugin_packs`)
	f.count(1, `SELECT count(*) FROM notifications WHERE deduplication_key LIKE 'pack_verified_published:%'`)
}
