package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
	"review/internal/schema"
)

func Open(file string) (*sql.DB, error) {
	if file == "" {
		return nil, errors.New("database path is required")
	}
	abs, err := filepath.Abs(file)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(abs), 0700); err != nil {
		return nil, err
	}
	path := filepath.ToSlash(abs)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-64000)&_pragma=temp_store(MEMORY)&_pragma=mmap_size(268435456)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	var mode string
	if err = db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil || mode != "wal" {
		db.Close()
		return nil, fmt.Errorf("WAL mode %q: %v", mode, err)
	}
	return db, nil
}

func Now() int64 { return time.Now().UnixMilli() }

// Migration files which rebuild referenced tables disable FK enforcement before BEGIN.
// Run the body and register the filename in one transaction on a single connection.
func Migrate(db *sql.DB) error { return migrate(db, schema.Files) }
func migrate(db *sql.DB, files fs.FS) error {
	names, err := fs.Glob(files, "*.sql")
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return errors.New("empty migration set")
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err = conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations(version TEXT PRIMARY KEY, applied_at INTEGER NOT NULL CHECK(applied_at>=0))`); err != nil {
		return err
	}
	for _, name := range names {
		data, e := fs.ReadFile(files, name)
		if e != nil {
			return e
		}
		script := strings.ReplaceAll(string(data), "\r\n", "\n")
		rebuild := strings.HasPrefix(script, "-- dsh:migration-transaction=off\n")
		if rebuild {
			_, body, ok := strings.Cut(script, "\nBEGIN;\n")
			sqlBody, _, end := strings.Cut(body, "\nCOMMIT;\n")
			if !ok || !end {
				return fmt.Errorf("invalid self-managed migration: %s", name)
			}
			script = sqlBody
			if _, err = conn.ExecContext(ctx, "PRAGMA foreign_keys=OFF"); err != nil {
				return err
			}
		}
		err = func() error {
			tx, e := conn.BeginTx(ctx, nil)
			if e != nil {
				return e
			}
			defer tx.Rollback()
			var done int
			if e = tx.QueryRow("SELECT count(*) FROM schema_migrations WHERE version=?", name).Scan(&done); e != nil || done != 0 {
				return e
			}
			if _, e = tx.Exec(script); e != nil {
				return e
			}
			if rebuild {
				if e = checkFK(tx); e != nil {
					return e
				}
			}
			if _, e = tx.Exec(`INSERT INTO schema_migrations(version,applied_at) VALUES(?,?)`, name, Now()); e != nil {
				return e
			}
			return tx.Commit()
		}()
		if rebuild {
			if _, e = conn.ExecContext(ctx, "PRAGMA foreign_keys=ON"); e != nil {
				return e
			}
		}
		if err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return checkFK(db)
}
func checkFK(db interface{ QueryRow(string, ...any) *sql.Row }) error {
	var bad int
	if err := db.QueryRow("SELECT count(*) FROM pragma_foreign_key_check").Scan(&bad); err != nil {
		return err
	}
	if bad != 0 {
		return fmt.Errorf("foreign key violations: %d", bad)
	}
	return nil
}
func Transaction(r *Request, fn func(*sql.Tx) error) error {
	tx, err := r.DB.BeginTx(r.R.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
