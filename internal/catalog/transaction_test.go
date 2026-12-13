package catalog

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestAdmissionRaceAndRollback(t *testing.T) {
	a := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ready := make(chan struct{}, 2)
	release := make(chan struct{})
	transport := fakeTransport(func(r *http.Request) (int, any) {
		switch r.URL.Path {
		case "/repos/test/repo":
			return 200, repositoryFixture()
		case "/repos/test/repo/contents/package.json":
			return 200, pkg("first", "patch.yml")
		case "/repos/test/repo/contents/patch.yml":
			select {
			case ready <- struct{}{}:
			case <-ctx.Done():
				return 0, nil
			}
			select {
			case <-release:
				return 200, M{"type": "file"}
			case <-ctx.Done():
				return 0, nil
			}
		}
		return 404, nil
	})
	attempt := func(key string) (M, error) {
		g := &github{ctx: ctx, transport: transport}
		return g.accept(a.DB, rawURL, audit{key: key, kind: "user", user: "user", reason: "test"}, false)
	}
	var wg sync.WaitGroup
	var results [2]M
	var errs [2]error
	for i := range results {
		wg.Add(1)
		go func() { defer wg.Done(); results[i], errs[i] = attempt("race") }()
	}
	for range results {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("network probe blocked by transaction")
		}
	}
	close(release)
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || results[0]["pluginId"] != results[1]["pluginId"] || results[0]["replayed"] == results[1]["replayed"] {
		t.Fatal(results, errs)
	}
	a.check(`SELECT count(*) FROM plugins`, 1)
	a.check(`SELECT count(*) FROM operation_records`, 1)
	a.exec(`UPDATE repositories SET full_name='before';UPDATE plugins SET display_name='before';CREATE TRIGGER fail_receipt BEFORE INSERT ON operation_records BEGIN SELECT RAISE(ABORT,'simulate receipt failure');END`)
	if _, e := attempt("must-fail"); e == nil {
		t.Fatal("receipt rejection ignored")
	}
	a.check(`SELECT count(*) FROM repositories WHERE full_name='before'`, 1)
	a.check(`SELECT count(*) FROM plugins WHERE display_name='before'`, 1)
}

func TestCorrectionRollback(t *testing.T) {
	a := setup(t)
	a.seed()
	m := a.call("POST", "plugins/p/corrections", "user", `{"proposed":{"description":"new"},"description":"why"}`, 201)
	a.exec(`CREATE TRIGGER fail_notice BEFORE INSERT ON notifications BEGIN SELECT RAISE(ABORT,'simulate failure');END`)
	a.call("POST", "admin/corrections/"+text(m["correctionId"])+"/handle", "admin", `{"action":"accept","reason":"ok"}`, 500)
	a.check(`SELECT count(*) FROM plugin_correction_requests WHERE state='open'`, 1)
	a.check(`SELECT count(*) FROM plugin_correction_handling_records`, 0)
	a.check(`SELECT count(*) FROM plugin_field_overrides`, 0)
}
