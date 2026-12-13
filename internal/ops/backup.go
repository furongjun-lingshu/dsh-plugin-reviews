package ops

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"review/internal/core"
)

var running sync.Mutex

// Backup writes an automatic recovery point and returns its absolute directory.
// An empty backupDir selects BACKUP_ROOT or the backups sibling of the data directory.
func Backup(db *sql.DB, mediaDir, backupDir string) (string, error) {
	dir, _, err := backup(context.Background(), db, mediaDir, backupDir, "auto")
	return dir, err
}

func backup(ctx context.Context, db *sql.DB, mediaDir, backupDir, label string) (string, core.M, error) {
	if !running.TryLock() {
		return "", nil, core.Conflict("已经有一份备份在进行中，请稍后刷新。")
	}
	defer running.Unlock()
	start := time.Now()
	path, err := databasePath(ctx, db)
	if err != nil {
		return "", nil, err
	}
	root, err := backupRoot(path, backupDir)
	if err != nil {
		return "", nil, err
	}
	keep, err := retention()
	if err != nil {
		return "", nil, err
	}
	if mediaDir == "" {
		mediaDir = strings.TrimSpace(os.Getenv("DSH_REVIEW_MEDIA_ROOT"))
	}
	if mediaDir == "" {
		mediaDir = filepath.Join(filepath.Dir(path), "media")
	}
	mediaDir, err = filepath.Abs(mediaDir)
	if err != nil {
		return "", nil, err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil, err
	}
	if info, e := os.Lstat(mediaDir); e == nil {
		if !info.IsDir() {
			return "", nil, errors.New("media root must be a directory, not a file or link")
		}
		mediaDir, err = filepath.EvalSymlinks(mediaDir)
		if err != nil {
			return "", nil, err
		}
		if rel, e := filepath.Rel(mediaDir, root); e == nil && filepath.IsLocal(rel) {
			return "", nil, errors.New("backup root cannot be inside media root")
		}
	} else if !errors.Is(e, fs.ErrNotExist) {
		return "", nil, e
	}

	// Never list, rotate or restore staging directories. Rename on the same volume
	// only after all files have been closed, verified and flushed.
	stage, err := os.MkdirTemp(root, ".partial-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(stage)
	name := start.Format("20060102-150405") + fmt.Sprintf("%03d-%s", start.Nanosecond()/1e6, label)
	dir := filepath.Join(root, name)
	if _, err = os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		return "", nil, errors.New("backup destination already exists or cannot be checked")
	}
	m, refs, err := snapshot(ctx, db, filepath.Join(stage, "app.sqlite"))
	if err != nil {
		return "", nil, err
	}
	media, err := archiveMedia(ctx, mediaDir, filepath.Join(stage, "media.tar.gz"), refs, path)
	if err != nil {
		return "", nil, err
	}
	m["media"], m["label"], m["dirName"] = media, label, name
	m["createdAt"] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	m["durationMs"] = time.Since(start).Milliseconds()
	m["source"] = core.M{"dbPath": path, "mediaRoot": mediaDir}
	err = writeFile(filepath.Join(stage, "manifest.json"), func(w io.Writer) error { return json.NewEncoder(w).Encode(m) })
	if err != nil {
		return "", nil, err
	}
	if err = syncDir(stage); err != nil {
		return "", nil, err
	}
	if err = ctx.Err(); err != nil {
		return "", nil, err
	}
	if err = os.Rename(stage, dir); err != nil {
		return "", nil, err
	}
	if err = syncDir(root); err != nil {
		return dir, m, err
	}
	return dir, m, prune(root, name, keep)
}

func prune(root, current string, keep int) error {
	if keep == 0 {
		return nil
	}
	names, err := backupNames(root)
	if err != nil {
		return err
	}
	for _, name := range names {
		if name == current {
			continue
		}
		dir := filepath.Join(root, name)
		// Never remove a similarly named unrelated directory or count a partial
		// legacy backup against the last known good recovery points.
		m := readManifest(dir)
		if m["dirName"] != name || m["dbFile"] != "app.sqlite" || m["integrityOk"] != true || m["countsMatch"] != true || !regular(filepath.Join(dir, "app.sqlite")) {
			continue
		}
		if m["media"] != nil {
			media, ok := m["media"].(core.M)
			if !ok || media["error"] != nil || !regular(filepath.Join(dir, "media.tar.gz")) {
				continue
			}
		}
		keep--
		if keep <= 0 {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeFile(path string, write func(io.Writer) error) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func counts(ctx context.Context, db *sql.DB, scan bool) (map[string]int64, error) {
	// Compare SQLite's fast count with an explicit row scan of the same immutable
	// database. Re-querying the live DB here would race committed WAL writes.
	count := "count(*)"
	if scan {
		count = "count(rowid)"
	}
	result := map[string]int64{}
	for _, table := range []string{"users", "plugins", "repositories", "reviews", "comments", "notifications"} {
		var n int64
		if err := db.QueryRowContext(ctx, "SELECT "+count+" FROM "+table).Scan(&n); err != nil {
			return nil, err
		}
		result[table] = n
	}
	return result, nil
}

func snapshot(ctx context.Context, db *sql.DB, dest string) (core.M, map[string]blob, error) {
	// VACUUM reads a consistent SQLite snapshot, including committed WAL pages.
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dest); err != nil {
		return nil, nil, err
	}
	if err := os.Chmod(dest, 0600); err != nil {
		return nil, nil, err
	}
	f, err := os.OpenFile(dest, os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return nil, nil, err
	}

	path := filepath.ToSlash(dest)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	copyDB, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, nil, err
	}
	defer copyDB.Close()
	var integrity string
	if err = copyDB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return nil, nil, err
	}
	if integrity != "ok" {
		return nil, nil, errors.New("backup failed integrity_check")
	}
	var version string
	if err = copyDB.QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&version); err != nil {
		return nil, nil, err
	}
	source, err := counts(ctx, copyDB, false)
	if err != nil {
		return nil, nil, err
	}
	verified, err := counts(ctx, copyDB, true)
	if err != nil {
		return nil, nil, err
	}
	if !maps.Equal(source, verified) {
		return nil, nil, errors.New("backup row counts changed; retry")
	}
	refs, err := mediaRefs(ctx, copyDB)
	if err != nil {
		return nil, nil, err
	}
	return core.M{"dbFile": "app.sqlite", "schemaVersion": version, "counts": source, "verifyCounts": verified,
		"countsMatch": true, "integrity": integrity, "integrityOk": true, "dbBytes": size, "dbSha256": hex.EncodeToString(h.Sum(nil))}, refs, nil
}
