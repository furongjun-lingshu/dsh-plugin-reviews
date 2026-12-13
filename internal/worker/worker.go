package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"time"

	"review/internal/catalog"
	"review/internal/content"
	"review/internal/core"
)

const (
	beatInterval     = 10 * time.Second
	scheduleInterval = time.Minute
)

type worker struct {
	db            *sql.DB
	owner, detail string
	started       int64
}

func newWorker(db *sql.DB) *worker {
	owner := "worker-" + core.ID()
	detail, _ := json.Marshal(core.M{"worker_reference": owner, "pid": os.Getpid()})
	return &worker{db: db, owner: owner, detail: string(detail), started: core.Now()}
}

func (w *worker) beat(ctx context.Context) error {
	_, err := w.db.ExecContext(ctx, `INSERT INTO runtime_heartbeats(name,started_at,beat_at,detail)
		VALUES ('worker',?,?,?) ON CONFLICT(name) DO UPDATE SET
		started_at=excluded.started_at,beat_at=excluded.beat_at,detail=excluded.detail`, w.started, core.Now(), w.detail)
	return err
}

// RunOnce recovers expired leases and executes at most one ready job. It never
// schedules discovery: draining a queue must not create new daily work.
func RunOnce(ctx context.Context, db *sql.DB) (bool, error) {
	return newWorker(db).once(ctx, false)
}

// Run stops claiming on cancellation. Already started handlers don't take a
// context, so keep their heartbeat and lease alive while draining them.
func Run(ctx context.Context, db *sql.DB) error {
	w := newWorker(db)
	var next time.Time
	for ctx.Err() == nil {
		now := time.Now()
		schedule := !now.Before(next)
		if schedule {
			next = now.Add(scheduleInterval)
		}
		handled, err := w.once(ctx, schedule)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			slog.Error("worker 循环出错", "error", err)
		} else if handled {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(idleInterval):
		}
	}
	return nil
}

func (w *worker) once(ctx context.Context, schedule bool) (bool, error) {
	if err := w.beat(ctx); err != nil {
		return false, err
	}
	if err := recoverExpired(ctx, w.db, core.Now()); err != nil {
		return false, err
	}
	if schedule && ctx.Err() == nil {
		if _, _, err := catalog.EnsureDaily(w.db, time.Now()); err != nil {
			slog.Warn("排入每日自动发现任务失败", "error", err)
		}
	}
	t, err := claim(ctx, w.db, w.owner, core.Now())
	if err != nil || t == nil {
		return false, err
	}
	return true, w.execute(t)
}

func (w *worker) execute(t *task) error {
	done := make(chan result, 1)
	go func() { done <- dispatch(w.db, t) }()
	beat := time.NewTicker(beatInterval)
	defer beat.Stop()
	renewal := time.NewTicker(renewInterval)
	defer renewal.Stop()
	var lost bool
	var err error
	for {
		select {
		case <-beat.C:
			if e := w.beat(context.Background()); e != nil {
				slog.Warn("worker 心跳失败", "error", e)
			}
		case <-renewal.C:
			var ok bool
			ok, err = renew(w.db, t, core.Now())
			if err != nil || !ok {
				lost = true
				renewal.Stop()
				slog.Warn("任务续租失败，放弃写回", "task_id", t.id, "error", err)
			}
		case res := <-done:
			if lost {
				return err
			}
			return finish(w.db, t, res, core.Now())
		}
	}
}

func dispatch(db *sql.DB, t *task) (res result) {
	defer func() {
		if recover() != nil {
			res = result{"error", "handler_threw", "处理器出现异常。"}
		}
	}()
	var err error
	switch t.kind {
	case "review_check", "review_publish", "comment_check", "comment_publish":
		var payload struct {
			ID    *string `json:"submission_id"`
			Camel string  `json:"submissionId"`
		}
		if json.Unmarshal(t.payload, &payload) != nil {
			return result{"skipped", "payload_missing_submission_id", "任务 payload 缺少有效的 submission_id。"}
		}
		id := payload.Camel
		if payload.ID != nil {
			id = *payload.ID
		}
		err = content.Process(db, t.kind, t.id, id)
	case "plugin_discovery":
		err = catalog.Discover(db, t.id, t.payload)
	default:
		return result{"skipped", "no_handler", "未注册任务处理器。"}
	}
	if err == nil {
		return result{outcome: "success"}
	}
	var domain *core.Error
	if errors.As(err, &domain) {
		// Upstream and rate-limit failures should retry; an explicit offline
		// switch is terminal even though it is reported as HTTP 503.
		terminalContent := t.kind != "plugin_discovery" && (domain.Status == 404 || domain.Status == 409 || domain.Status == 422)
		if domain.Code == "discovery_disabled" || domain.Code == "input_invalid" || domain.Code == "payload_missing_submission_id" || terminalContent {
			return result{"skipped", domain.Code, domain.Message}
		}
		return result{"error", domain.Code, domain.Message}
	}
	code := "handler_threw"
	if t.kind == "plugin_discovery" {
		code = "discovery_failed"
	}
	return result{"error", code, err.Error()}
}
