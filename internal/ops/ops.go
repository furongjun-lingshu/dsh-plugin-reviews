// Package ops provides the public readiness probe and admin recovery points.
package ops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"review/internal/core"
)

func Register(a *core.App) {
	a.Handle("GET /api/admin/backups", core.Admin, listBackups)
	a.Handle("POST /api/admin/backups", core.Admin, createBackup)
	a.Handle("GET /api/admin/health", core.Admin, func(r *core.Request) (any, error) {
		return healthReport(r), nil
	})
	a.Handle("GET /api/health", core.Public, health)
}

func databasePath(ctx context.Context, db *sql.DB) (string, error) {
	var path string
	err := db.QueryRowContext(ctx, `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&path)
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", errors.New("expected a file-backed database")
	}
	return filepath.Abs(path)
}

func backupRoot(dbPath, dir string) (string, error) {
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("BACKUP_ROOT"))
	}
	if dir == "" {
		dir = filepath.Join(filepath.Dir(dbPath), "..", "backups")
	}
	return filepath.Abs(dir)
}

func retention() (int, error) {
	s := strings.TrimSpace(os.Getenv("BACKUP_KEEP"))
	if s == "" {
		return 14, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, errors.New("BACKUP_KEEP must be a non-negative integer")
	}
	return n, nil
}

var backupName = regexp.MustCompile(`^[0-9]{8}-[0-9]{9}-[a-z0-9-]+$`)

func backupNames(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && backupName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	slices.Reverse(names) // ReadDir is sorted by filename.
	return names, nil
}

func regular(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func readManifest(dir string) core.M {
	path := filepath.Join(dir, "manifest.json")
	if !regular(path) {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, 1<<20))
	var m core.M
	if err != nil || json.Unmarshal(buf, &m) != nil {
		return nil
	}
	return m
}

func summary(dir string) core.M {
	m := readManifest(dir)
	counts, _ := m["counts"].(map[string]any)
	if counts == nil {
		counts = core.M{}
	}
	return core.M{
		"dirName": filepath.Base(dir), "createdAt": m["createdAt"], "label": m["label"],
		"schemaVersion": m["schemaVersion"], "counts": counts, "dbBytes": m["dbBytes"],
		"integrity": m["integrity"], "integrityOk": m["integrityOk"],
		"hasMedia": regular(filepath.Join(dir, "media.tar.gz")), "dirBytes": nil,
	}
}

func listBackups(r *core.Request) (any, error) {
	path, err := databasePath(r.R.Context(), r.DB)
	if err != nil {
		return nil, err
	}
	root, err := backupRoot(path, "")
	if err != nil {
		return nil, err
	}
	keep, err := retention()
	if err != nil {
		return nil, err
	}
	names, err := backupNames(root)
	if err != nil {
		return nil, err
	}
	backups := make([]core.M, min(20, len(names)))
	for i := range backups {
		backups[i] = summary(filepath.Join(root, names[i]))
	}
	var last any
	if len(backups) > 0 {
		last = backups[0]["createdAt"]
	}
	return core.M{"backupRoot": root, "keep": keep, "backups": backups, "lastBackupAt": last}, nil
}

func createBackup(r *core.Request) (any, error) {
	ctx, cancel := context.WithTimeout(r.R.Context(), 120*time.Second)
	defer cancel()
	dir, m, err := backup(ctx, r.DB, r.App.MediaDir, "", "manual")
	if err != nil {
		return nil, err
	}
	return r.JSON(http.StatusCreated, core.M{
		"ok": true, "dir": dir, "createdAt": m["createdAt"], "schemaVersion": m["schemaVersion"],
		"counts": m["counts"], "dbBytes": m["dbBytes"], "durationMs": m["durationMs"],
	})
}
