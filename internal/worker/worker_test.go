package worker

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"review/internal/core"
)

func setup(t *testing.T) *sql.DB {
	t.Helper()
	t.Setenv("DSH_REVIEW_CATALOG_OFFLINE", "1")
	return core.TestApp(t).DB
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}
func want(t *testing.T, db *sql.DB, expected, q string, args ...any) {
	t.Helper()
	var got string
	if err := db.QueryRow(q, args...).Scan(&got); err != nil || got != expected {
		t.Fatalf("%s: got %q, want %q, err=%v", q, got, expected, err)
	}
}
func enqueue(t *testing.T, db *sql.DB, id, kind, payload string) {
	t.Helper()
	exec(t, db, `INSERT INTO background_tasks(id,task_type,deduplication_key,payload,scheduling_group,processing_state,available_at,created_at,updated_at)
		VALUES(?,?,?,?,'test','queued',1,1,1)`, id, kind, id, payload)
}
func run(t *testing.T, db *sql.DB, expected bool) {
	t.Helper()
	if got, err := RunOnce(t.Context(), db); err != nil || got != expected {
		t.Fatalf("RunOnce: %v, %v; want %v", got, err, expected)
	}
}
func take(t *testing.T, db *sql.DB, now int64) *task {
	t.Helper()
	job, err := claim(t.Context(), db, "test", now)
	if err != nil || job == nil {
		t.Fatalf("claim: %v, %v", job, err)
	}
	return job
}

func TestRunOnceTerminalAndIdle(t *testing.T) {
	db := setup(t)
	run(t, db, false)
	want(t, db, "1", `SELECT count(*) FROM runtime_heartbeats WHERE name='worker' AND beat_at>=started_at AND json_extract(detail,'$.worker_reference') LIKE 'worker-%' AND json_extract(detail,'$.pid')>0`)
	for _, tc := range []struct{ kind, payload, code string }{
		{"review_check", `{"submission_id":"missing"}`, "submission_missing"},
		{"comment_publish", `{"submissionId":"missing"}`, "submission_missing"},
		{"comment_check", `{"submission_id":" "}`, "payload_missing_submission_id"},
		{"review_publish", `{"submissionId":42}`, "payload_missing_submission_id"},
		{"plugin_discovery", `{}`, "discovery_disabled"},
	} {
		enqueue(t, db, tc.kind, tc.kind, tc.payload)
		run(t, db, true)
		want(t, db, "1", `SELECT count(*) FROM background_tasks t JOIN background_task_attempts a ON t.id=a.task_id
			WHERE t.id=? AND t.processing_state='skipped' AND t.attempt_count=1 AND t.last_error_code=? AND t.last_error_summary<>''
			AND a.outcome='skipped' AND a.error_code=t.last_error_code AND a.finished_at=t.finished_at AND a.deadline_at-a.started_at=300000`, tc.kind, tc.code)
	}
	run(t, db, false)
}

func TestCheckAndHiddenPublish(t *testing.T) {
	db := setup(t)
	exec(t, db, `BEGIN;
	INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES('author','author','user','active',1,1);
	INSERT INTO repositories(id,github_repository_id,full_name,html_url,created_at,updated_at) VALUES('repo','1','test/name','https://example.invalid',1,1);
	INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES('plugin','repo','dir',1,1);
	INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES('review','review','author','review',1);
	INSERT INTO reviews(id,plugin_id) VALUES('review','plugin');
	INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,submitted_at)
		VALUES('rev','review',1,'plugin','标题','正文','{"kind":"unknown"}','{"kind":"unknown"}',1);
	UPDATE reviews SET latest_submitted_revision_id='rev';
	INSERT INTO content_drafts(id,owner_id,draft_type,review_id,payload,created_at,saved_at) VALUES('draft','author','review','review','{}',1,1);
	INSERT INTO content_submissions(id,submitted_by,submission_type,review_revision_id,draft_id,draft_save_version,request_key,request_digest,processing_state,publication_context,submitted_at,updated_at)
		VALUES('sub','author','review_revision','rev','draft',0,'key',hex(zeroblob(32)),'approved','{}',1,1);
	COMMIT;`)
	enqueue(t, db, "check-a", "review_check", `{"submissionId":"sub"}`)
	enqueue(t, db, "check-b", "review_check", `{"submission_id":"sub"}`)
	run(t, db, true)
	run(t, db, true)
	want(t, db, "2", `SELECT count(*) FROM background_tasks WHERE processing_state='succeeded' AND last_error_code IS NULL`)
	want(t, db, "1", `SELECT count(*) FROM background_tasks WHERE task_type='review_publish' AND processing_state='queued'`)
	exec(t, db, `UPDATE content_entities SET hidden_at=2,hidden_by='author',hidden_reason='moderated',visibility_control_version=visibility_control_version+1`)
	run(t, db, true)
	want(t, db, "publish_target_hidden", `SELECT last_error_code FROM background_tasks WHERE task_type='review_publish' AND processing_state='skipped'`)
	run(t, db, false)
}

func TestLeaseRecoveryAndRetryBudget(t *testing.T) {
	db := setup(t)
	enqueue(t, db, "task", "review_check", `{}`)
	first := take(t, db, 1000)
	if ok, err := renew(db, first, 31000); !ok || err != nil {
		t.Fatal(ok, err)
	}
	want(t, db, "151000", `SELECT lease_expires_at FROM background_tasks`)
	want(t, db, "31000", `SELECT last_progress_at FROM background_task_attempts`)
	if ok, err := renew(db, first, 151000); ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := finish(db, first, result{outcome: "success"}, 151000); err != nil {
		t.Fatal(err)
	}
	want(t, db, "running", `SELECT processing_state FROM background_tasks`)
	if err := recoverExpired(t.Context(), db, 151000); err != nil {
		t.Fatal(err)
	}
	want(t, db, "lease_expired", `SELECT outcome FROM background_task_attempts`)
	want(t, db, "181000", `SELECT available_at FROM background_tasks WHERE processing_state='retry_wait' AND retry_cycle=2 AND cycle_attempt_count=0 AND finished_at IS NULL`)
	if job, err := claim(t.Context(), db, "test", 180999); job != nil || err != nil {
		t.Fatal(job, err)
	}
	second := take(t, db, 181000)
	if ok, err := renew(db, first, 181001); ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := finish(db, first, result{outcome: "success"}, 181001); err != nil {
		t.Fatal(err)
	}
	want(t, db, second.token, `SELECT execution_token FROM background_tasks`)
	fail := result{"error", "busy", "busy"}
	if err := finish(db, second, fail, 182000); err != nil {
		t.Fatal(err)
	}
	want(t, db, "302000", `SELECT available_at FROM background_tasks WHERE processing_state='retry_wait' AND last_error_code='busy'`)
	third := take(t, db, 302000)
	want(t, db, "1", `SELECT count(*) FROM background_tasks WHERE last_error_code IS NULL AND last_error_summary IS NULL`)
	if err := finish(db, third, fail, 303000); err != nil {
		t.Fatal(err)
	}
	want(t, db, "3", `SELECT attempt_count FROM background_tasks WHERE processing_state='failed' AND finished_at=303000 AND cycle_attempt_count=1`)
	want(t, db, "3", `SELECT count(DISTINCT execution_token) FROM background_task_attempts WHERE attempt_number=retry_cycle AND finished_at IS NOT NULL`)
	run(t, db, false)
}

func TestConcurrentClaimLimitAndDeadline(t *testing.T) {
	db := setup(t)
	for _, id := range []string{"e", "d", "c", "b", "a"} {
		enqueue(t, db, id, "review_check", `{}`)
	}
	ctx := t.Context()
	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { _, err := claim(ctx, db, core.ID(), 1); errs <- err }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	want(t, db, "e", `SELECT id FROM background_tasks WHERE processing_state='queued'`)
	want(t, db, "4", `SELECT count(DISTINCT task_id) FROM background_task_attempts WHERE attempt_number=1`)
	var job task
	if err := db.QueryRow(`SELECT task_id,execution_token,deadline_at FROM background_task_attempts LIMIT 1`).Scan(&job.id, &job.token, &job.deadline); err != nil {
		t.Fatal(err)
	}
	for _, now := range []int64{100001, 200001, 290001} {
		if ok, err := renew(db, &job, now); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	want(t, db, "300001", `SELECT lease_expires_at FROM background_tasks WHERE id=?`, job.id)
}

func TestFinishRollbackPreservesLeaseAndProgress(t *testing.T) {
	db := setup(t)
	enqueue(t, db, "task", "review_check", `{}`)
	job := take(t, db, 1000)
	exec(t, db, `UPDATE background_tasks SET progress='{"done":1}';
		CREATE TRIGGER reject_finish BEFORE UPDATE ON background_task_attempts BEGIN SELECT RAISE(ABORT,'unavailable'); END`)
	if err := finish(db, job, result{outcome: "success"}, 1001); err == nil {
		t.Fatal("expected attempt update to fail")
	}
	want(t, db, job.token, `SELECT execution_token FROM background_tasks WHERE processing_state='running'`)
	exec(t, db, `DROP TRIGGER reject_finish`)
	if err := finish(db, job, result{outcome: "success"}, 1002); err != nil {
		t.Fatal(err)
	}
	want(t, db, `{"done":1}`, `SELECT progress FROM background_tasks WHERE processing_state='succeeded'`)
}

func TestRollbackAndCancellation(t *testing.T) {
	db := setup(t)
	enqueue(t, db, "task", "review_check", `{}`)
	exec(t, db, `CREATE TRIGGER reject_attempt BEFORE INSERT ON background_task_attempts BEGIN SELECT RAISE(ABORT,'unavailable'); END`)
	if ok, err := RunOnce(t.Context(), db); ok || err == nil {
		t.Fatal(ok, err)
	}
	want(t, db, "0", `SELECT attempt_count FROM background_tasks WHERE processing_state='queued'`)
	exec(t, db, `DROP TRIGGER reject_attempt`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, db) }()
	deadline := time.After(5 * time.Second)
	for {
		var finished bool
		if err := db.QueryRow(`SELECT finished_at IS NOT NULL FROM background_tasks`).Scan(&finished); err != nil {
			t.Fatal(err)
		}
		if finished {
			break
		}
		select {
		case <-deadline:
			t.Fatal("worker not processing queued work")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-deadline:
		t.Fatal("idle worker did not stop")
	}
}
