package ops

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"review/internal/core"
)

type blob struct {
	size int64
	hash string
}

// Validate against the snapshot, not the changing live set of uploads.
func mediaRefs(ctx context.Context, db *sql.DB) (map[string]blob, error) {
	rows, err := db.QueryContext(ctx, `SELECT storage_key,byte_size,content_hash FROM attachment_blobs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	refs := map[string]blob{}
	for rows.Next() {
		var key string
		var b blob
		if err := rows.Scan(&key, &b.size, &b.hash); err != nil {
			return nil, err
		}
		refs[key] = b
	}
	return refs, rows.Err()
}

func archiveMedia(ctx context.Context, dir, dest string, refs map[string]blob, dbPath string) (core.M, error) {
	root, err := os.OpenRoot(dir)
	if errors.Is(err, fs.ErrNotExist) && len(refs) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	h := sha256.New()
	err = writeFile(dest, func(w io.Writer) error {
		gz := gzip.NewWriter(io.MultiWriter(w, h))
		tw := tar.NewWriter(gz)
		err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if name == "." {
				return nil
			}
			if strings.ContainsAny(name, `\:`) {
				return errors.New("unsafe media path")
			}
			// Some installations place the SQLite file alongside media. Do not
			// include a second, inconsistent copy of the database or WAL in the tar.
			path := filepath.Join(dir, name)
			if path == dbPath || path == dbPath+"-wal" || path == dbPath+"-shm" || path == dbPath+"-journal" {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() && !info.IsDir() {
				return fmt.Errorf("unsupported media entry %q", name)
			}
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = name
			hdr.Mode = 0600
			if info.IsDir() {
				hdr.Mode = 0700
				hdr.Name += "/"
			}
			if err = tw.WriteHeader(hdr); err != nil || info.IsDir() {
				return err
			}
			f, err := root.Open(filepath.FromSlash(name))
			if err != nil {
				return err
			}
			defer f.Close()
			digest := sha256.New()
			n, err := io.Copy(io.MultiWriter(tw, digest), f)
			if err != nil {
				return err
			}
			if b, ok := refs[name]; ok {
				if n != b.size || hex.EncodeToString(digest.Sum(nil)) != b.hash {
					return fmt.Errorf("invalid media content for %q", name)
				}
				delete(refs, name)
			}
			return nil
		})
		return errors.Join(err, tw.Close(), gz.Close())
	})
	if err != nil {
		return nil, err
	}
	if len(refs) != 0 {
		return nil, fmt.Errorf("missing %d referenced media files", len(refs))
	}
	info, err := os.Stat(dest)
	if err != nil {
		return nil, err
	}
	return core.M{"bytes": info.Size(), "sha256": hex.EncodeToString(h.Sum(nil))}, nil
}
