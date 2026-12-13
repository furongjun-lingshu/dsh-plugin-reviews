// Package worker runs the SQLite background queue. Business handlers own their
// own transactions and deduplication keys; no queue lock spans a handler call.
package worker

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"time"

	"review/internal/core"
)

const (
	maxRunning     = 4
	leaseDuration  = 120 * time.Second
	renewInterval  = 30 * time.Second
	attemptTimeout = 300 * time.Second
	idleInterval   = 10 * time.Second
	maxAttempts    = 3
)

type task struct {
	id, kind, token string
	payload         []byte
	attempt         int
	deadline        int64
}

type result struct {
	outcome, code, summary string
}

// Selection, reservation and the attempt record are one atomic operation.
// The first statement writes, so even deferred transactions cannot race on
// the candidate or the site-wide limit.
func claim(ctx context.Context, db *sql.DB, owner string, now int64) (*task, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t := &task{token: rand.Text(), deadline: now + attemptTimeout.Milliseconds()}
	var cycle int
	err = tx.QueryRowContext(ctx, `UPDATE background_tasks SET
		processing_state='running', lease_owner=?, lease_expires_at=?, execution_token=?,
		attempt_count=attempt_count+1, cycle_attempt_count=cycle_attempt_count+1,
		last_error_code=NULL, last_error_summary=NULL, updated_at=?
		WHERE id=(SELECT id FROM background_tasks
			WHERE processing_state IN ('queued','retry_wait') AND available_at<=? AND execution_token IS NULL
			ORDER BY available_at, created_at, id LIMIT 1)
		AND (SELECT count(*) FROM background_tasks WHERE processing_state='running') < ?
		RETURNING id,task_type,payload,attempt_count,retry_cycle`,
		owner, now+leaseDuration.Milliseconds(), t.token, now, now, maxRunning).
		Scan(&t.id, &t.kind, &t.payload, &t.attempt, &cycle)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO background_task_attempts
		(id,task_id,attempt_number,retry_cycle,execution_token,worker_reference,started_at,last_progress_at,deadline_at)
		VALUES (?,?,?,?,?,?,?,?,?)`, core.ID(), t.id, t.attempt, cycle, t.token, owner, now, now, t.deadline)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return t, nil
}

// A delayed worker must never revive a dead lease or take over a new attempt.
const live = `id=? AND execution_token=? AND processing_state='running' AND lease_expires_at>?`

func renew(db *sql.DB, t *task, now int64) (bool, error) {
	if now >= t.deadline {
		return false, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	until := min(now+leaseDuration.Milliseconds(), t.deadline)
	r, err := tx.Exec(`UPDATE background_tasks SET lease_expires_at=?,updated_at=? WHERE `+live,
		until, now, t.id, t.token, now)
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return false, err
	}
	_, err = tx.Exec(`UPDATE background_task_attempts SET last_progress_at=?
		WHERE task_id=? AND execution_token=? AND outcome IS NULL`, now, t.id, t.token)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func finish(db *sql.DB, t *task, res result, now int64) error {
	if now >= t.deadline {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = settle(tx, t, res, now); err != nil {
		return err
	}
	return tx.Commit()
}

// Normal errors and expired leases spend the same cumulative retry budget.
// Starting another cycle resets only cycle_attempt_count, not attempt_count.
func settle(tx *sql.Tx, t *task, res result, now int64) error {
	guard := live
	if res.outcome == "lease_expired" {
		guard = `id=? AND execution_token=? AND processing_state='running' AND lease_expires_at<=?`
	}
	state, available := "failed", now
	finished := sql.NullInt64{Int64: now, Valid: true}
	switch res.outcome {
	case "success":
		state = "succeeded"
	case "skipped":
		state = "skipped"
	default:
		if t.attempt < maxAttempts {
			state = "retry_wait"
			finished.Valid = false
			backoff := 30 * time.Second
			if t.attempt == 2 {
				backoff = 120 * time.Second
			}
			available += backoff.Milliseconds()
		}
	}
	r, err := tx.Exec(`UPDATE background_tasks SET processing_state=?,available_at=?,
		lease_owner=NULL,lease_expires_at=NULL,execution_token=NULL,
		last_error_code=NULLIF(?,''),last_error_summary=NULLIF(?,''),updated_at=?,finished_at=?,
		retry_cycle=retry_cycle+?,cycle_attempt_count=CASE WHEN ? THEN 0 ELSE cycle_attempt_count END
		WHERE `+guard, state, available, res.code, res.summary, now, finished, !finished.Valid, !finished.Valid, t.id, t.token, now)
	if err != nil {
		return err
	}
	// A lost lease is not a handler failure. Leave even the attempt untouched.
	if n, err := r.RowsAffected(); err != nil || n != 1 {
		return err
	}
	_, err = tx.Exec(`UPDATE background_task_attempts SET outcome=?,finished_at=?,error_code=NULLIF(?,''),last_progress_at=?
		WHERE task_id=? AND execution_token=? AND outcome IS NULL`, res.outcome, now, res.code, now, t.id, t.token)
	return err
}

func recoverExpired(ctx context.Context, db *sql.DB, now int64) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id,execution_token,attempt_count FROM background_tasks
		WHERE processing_state='running' AND lease_expires_at<=?`, now)
	if err != nil {
		return err
	}
	defer rows.Close()
	var expired []task
	for rows.Next() {
		var t task
		if err = rows.Scan(&t.id, &t.token, &t.attempt); err != nil {
			return err
		}
		expired = append(expired, t)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for i := range expired {
		if err = settle(tx, &expired[i], result{"lease_expired", "lease_expired", "执行租约到期，任务被回收重新安排。"}, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}
