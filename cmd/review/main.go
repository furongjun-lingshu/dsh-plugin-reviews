// Command review runs the web server, queue worker and offline maintenance tasks.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"review/internal/auth"
	"review/internal/catalog"
	"review/internal/community"
	"review/internal/content"
	"review/internal/core"
	"review/internal/forum"
	"review/internal/media"
	"review/internal/member"
	"review/internal/ops"
	"review/internal/packs"
	"review/internal/schema"
	"review/internal/site"
	"review/internal/worker"
)

func routes(a *core.App) (*site.Site, error) {
	for _, register := range []func(*core.App){auth.Register, catalog.Register, community.Register, content.Register, forum.Register, media.Register, member.Register, ops.Register, packs.Register} {
		register(a)
	}
	return site.New(a)
}
func env(key, fallback string) string {
	if s := strings.TrimSpace(os.Getenv(key)); s != "" {
		return s
	}
	return fallback
}
func check(db *sql.DB) error {
	names, err := fs.Glob(schema.Files, "*.sql")
	if err != nil {
		return err
	}
	rows, err := db.Query("SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		return fmt.Errorf("run migrate first: %w", err)
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		var name string
		if e := rows.Scan(&name); e != nil {
			return e
		}
		if i >= len(names) || names[i] != name {
			return fmt.Errorf("unexpected migration %s: check database version", name)
		}
		i++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if i != len(names) {
		return errors.New("missing migrations: run migrate first")
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("foreign key violations: %d", n)
	}
	return nil
}
func run(ctx context.Context, args []string) error {
	const usage = "usage: review migrate | check | serve | web | worker | backup"
	if len(args) != 1 {
		return errors.New(usage)
	}
	cmd := args[0]
	switch cmd {
	case "check", "serve", "web", "worker", "backup", "migrate":
	default:
		return errors.New(usage)
	}
	file := env("DSH_REVIEW_DB_PATH", ".data/app.sqlite")
	mediaDir := env("DSH_REVIEW_MEDIA_DIR", filepath.Join(filepath.Dir(file), "media"))
	if cmd != "migrate" {
		if _, err := os.Stat(file); err != nil {
			return fmt.Errorf("check DSH_REVIEW_DB_PATH or run migrate: %w", err)
		}
	}
	db, err := core.Open(file)
	if err != nil {
		return err
	}
	defer db.Close()
	if cmd == "migrate" {
		if err = core.Migrate(db); err != nil {
			return err
		}
	}
	if err = check(db); err != nil {
		return err
	}
	switch cmd {
	case "check", "migrate":
		fmt.Println("SQLite schema and foreign keys OK")
		return nil
	case "backup":
		dir, e := ops.Backup(db, mediaDir, "")
		if e == nil {
			fmt.Println(dir)
		}
		return e
	case "worker":
		return worker.Run(ctx, db)
	}
	if err = os.MkdirAll(mediaDir, 0700); err != nil {
		return err
	}
	dev := env("REVIEW_ENV", "production") == "development"
	host := env("DSH_REVIEW_HOST", "127.0.0.1")
	if dev && host != "localhost" && !net.ParseIP(host).IsLoopback() {
		return errors.New("development mode requires a loopback listener")
	}
	a := &core.App{DB: db, MediaDir: mediaDir, Secure: !dev}
	pages, err := routes(a)
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(host, env("PORT", "3100"))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	server := &http.Server{Addr: addr, Handler: a, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 2 * time.Minute, WriteTimeout: 3 * time.Minute, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 64 << 10}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 2)
	n := 1
	if cmd == "serve" {
		n++
		go func() { done <- worker.Run(ctx, db) }()
	}
	slog.Info("review ready", "addr", ln.Addr(), "api", len(a.Routes), "pages", len(pages.Pages), "mode", cmd)
	go func() {
		err := server.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		done <- err
	}()
	select {
	case <-ctx.Done():
	case err = <-done:
		n--
	}
	cancel()
	deadline, stop := context.WithTimeout(context.Background(), 30*time.Second)
	defer stop()
	err = errors.Join(err, server.Shutdown(deadline))
	for ; n > 0; n-- {
		err = errors.Join(err, <-done)
	}
	return err
}
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		slog.Error("review", "error", err)
		os.Exit(1)
	}
}
