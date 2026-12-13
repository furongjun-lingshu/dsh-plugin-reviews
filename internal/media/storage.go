package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path"
	"strings"

	"github.com/HugoSmits86/nativewebp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
	"review/internal/core"
)

const (
	maxBytes  = 10 << 20
	maxPixels = 40_000_000
	maxEdge   = 1280
)

func digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

func readObject(root *os.Root, key string, size int) ([]byte, error) {
	f, err := root.Open(key)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(size)+1))
	if err != nil {
		return nil, err
	}
	if len(b) != size {
		return nil, errors.New("incorrect object size")
	}
	return b, nil
}

// Verify the bytes on disk before exposing the final name. For chunks, the
// caller only performs Rename after rechecking the offset under the DB lock.
func stage(root *os.Root, b []byte) (string, error) {
	name := ".upload-" + core.ID()
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		var stored []byte
		stored, err = readObject(root, name, len(b))
		if err == nil && !bytes.Equal(stored, b) {
			err = errors.New("object verification failed")
		}
	}
	if err != nil {
		root.Remove(name)
		return "", err
	}
	return name, nil
}
func writeRoot(dir string) (*os.Root, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return os.OpenRoot(dir)
}
func install(root *os.Root, name, key string) error {
	if err := root.MkdirAll(path.Dir(key), 0700); err != nil {
		return err
	}
	return root.Rename(name, key)
}

type variant struct {
	id, key, mime, hash string
	size, w, h          int
}
type picture struct {
	id, name string
	files    [2]variant
}

func (p picture) url() string { return "/media/" + p.id + "/DISPLAY" }
func (p picture) discard(dir string) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	for _, f := range p.files {
		if f.key != "" {
			root.Remove(f.key)
		}
	}
	root.Remove("attachments/" + p.id)
}

// Bound concurrent full image decodes independently of request-body size.
var decoding = make(chan struct{}, 2)

func prepare(r *core.Request, id, name string, data []byte) (picture, string, error) {
	p := picture{id: id, name: name}
	limit, err := setting(r.DB, "media.max_image_bytes", maxBytes)
	if err != nil {
		return p, "storage_error", err
	}
	if len(data) == 0 {
		return p, "empty_file", core.Invalid("文件内容为空。")
	}
	if len(data) > limit {
		return p, "too_large", core.Invalid("单张图片超过大小限制。")
	}
	select {
	case decoding <- struct{}{}:
		defer func() { <-decoding }()
	case <-r.R.Context().Done():
		return p, "storage_error", r.R.Context().Err()
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	bad := core.Invalid("无法解析为图片（文件可能损坏或不是图片）。")
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return p, "decode_failed", bad
	}
	if format != "jpeg" && format != "png" && format != "webp" {
		return p, "unsupported_format", core.Invalid("只支持 JPG、PNG、WebP。")
	}
	w, h := cfg.Width, cfg.Height
	if w > maxPixels/h {
		return p, "too_many_pixels", core.Invalid("图片像素数超过上限（40000000 像素）。")
	}
	img, actual, err := image.Decode(bytes.NewReader(data))
	if err != nil || actual != format || img.Bounds().Dx() != w || img.Bounds().Dy() != h {
		return p, "decode_failed", bad
	}
	display := data
	if edge := max(w, h); edge > maxEdge {
		w = max(1, (w*maxEdge+edge/2)/edge)
		h = max(1, (h*maxEdge+edge/2)/edge)
		dst := image.NewNRGBA(image.Rect(0, 0, w, h))
		draw.ApproxBiLinear.Scale(dst, dst.Bounds(), img, img.Bounds(), draw.Src, nil)
		var out bytes.Buffer
		switch format {
		case "png":
			err = png.Encode(&out, dst)
		case "jpeg":
			err = jpeg.Encode(&out, dst, &jpeg.Options{Quality: 82})
		case "webp":
			err = nativewebp.Encode(&out, dst, nil)
		}
		if err != nil {
			return p, "decode_failed", bad
		}
		display = out.Bytes()
	}
	root, err := writeRoot(r.App.MediaDir)
	if err != nil {
		return p, "storage_error", err
	}
	defer root.Close()
	for i, body := range [][]byte{data, display} {
		key := "attachments/" + id + "/" + []string{"ORIGINAL", "DISPLAY"}[i]
		tmp, e := stage(root, body)
		if e == nil {
			e = install(root, tmp, key)
			if e != nil {
				root.Remove(tmp)
			}
		}
		if e != nil {
			p.discard(r.App.MediaDir)
			return p, "storage_error", e
		}
		p.files[i] = variant{core.ID(), key, "image/" + format, digest(body), len(body), w, h}
	}
	p.files[0].w = cfg.Width
	p.files[0].h = cfg.Height
	return p, "", nil
}
func (f variant) role() string { return strings.ToLower(path.Base(f.key)) }
