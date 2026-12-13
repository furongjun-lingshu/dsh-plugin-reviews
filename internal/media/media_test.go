package media

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"github.com/HugoSmits86/nativewebp"
	"hash/crc32"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"review/internal/core"
	"testing"
)

type fixture struct {
	*testing.T
	*core.App
}

func (f fixture) exec(q string, args ...any) {
	f.Helper()
	if _, err := f.DB.Exec(q, args...); err != nil {
		f.Fatal(err)
	}
}
func (f fixture) count(want int, q string, args ...any) {
	f.Helper()
	var n int
	if e := f.DB.QueryRow(q, args...).Scan(&n); e != nil || want != n {
		f.Fatalf("%s: got %d want %d, %v", q, n, want, e)
	}
}
func setup(t *testing.T) fixture {
	t.Helper()
	f := fixture{t, core.TestApp(t)}
	Register(f.App)
	t.Setenv("DSH_REVIEW_CATALOG_OFFLINE", "1")
	for _, u := range []string{"alice", "bob", "admin"} {
		role := "user"
		if u == "admin" {
			role = u
		}
		f.exec(`INSERT INTO users(id,nickname,role,account_status,created_at,updated_at) VALUES(?,?,?,'active',0,0)`, u, u, role)
		expiry := core.Now() + 3600000
		f.exec(`INSERT INTO user_sessions(id,user_id,token_digest,created_at,expires_at,absolute_expires_at,last_seen_at,last_renewed_at) VALUES(?,?,?,0,?,?,0,0)`, u, u, core.Digest(u), expiry, expiry)
	}
	f.exec(`INSERT INTO content_drafts(id,owner_id,draft_type,payload,created_at,saved_at) VALUES('d','alice','pack','{}',1,1),('other','bob','pack','{}',1,1)`)
	return f
}
func (f fixture) request(status int, user, method, url string, b []byte) *httptest.ResponseRecorder {
	f.Helper()
	req := httptest.NewRequest(method, url, bytes.NewReader(b))
	if user != "" {
		req.AddCookie(&http.Cookie{Name: f.CookieName(), Value: user})
	}
	w := httptest.NewRecorder()
	f.ServeHTTP(w, req)
	if w.Code != status {
		f.Fatalf("%s %s as %s: expected %d got %d %s", method, url, user, status, w.Code, w.Body.String())
	}
	return w
}
func (f fixture) call(status int, user, method, url string, b any) M {
	f.Helper()
	raw, ok := b.([]byte)
	if !ok {
		raw = []byte(encoded(b))
	}
	w := f.request(status, user, method, url, raw)
	var res struct {
		Data, Error M
		OK          bool
	}
	if e := json.Unmarshal(w.Body.Bytes(), &res); e != nil || res.OK != (status < 400) {
		f.Fatalf("response %s: %v", w.Body.String(), e)
	}
	if status >= 400 {
		return res.Error
	}
	return res.Data
}
func (f fixture) register() string {
	f.Helper()
	return f.call(201, "alice", "POST", "/api/drafts/d/attachments", M{"originalFilename": "../../a.png"})["attachmentId"].(string)
}
func sample(t *testing.T, format string, width int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, 16))
	var b bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&b, img)
	case "jpeg":
		err = jpeg.Encode(&b, img, nil)
	case "webp":
		err = nativewebp.Encode(&b, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func TestVariantsAndVisibility(t *testing.T) {
	f := setup(t)
	f.call(403, "bob", "POST", "/api/drafts/d/attachments", M{"originalFilename": "a"})
	id := f.register()
	base := "/api/attachments/" + id
	pngData := sample(t, "png", 2560)
	f.call(403, "bob", "GET", base, nil)
	f.call(403, "bob", "PUT", base+"/file", pngData)
	f.call(403, "alice", "PUT", base+"/file?usage=cover&draftId=other", pngData)
	v := f.call(200, "alice", "PUT", base+"/file?usage=cover&draftId=d", pngData)
	if v["processingState"] != "ready" || v["width"] != 1280.0 || v["height"] != 8.0 || id == v["displayFileId"] {
		t.Fatal(v)
	}
	f.count(2, `SELECT COUNT(*) FROM attachment_blobs`)
	f.count(1, `SELECT COUNT(*) FROM draft_attachment_links WHERE usage='cover' AND file_id=?`, v["displayFileId"])
	f.call(409, "alice", "PUT", base+"/file", pngData)
	display := v["displayUrl"].(string)
	original := "/media/" + id + "/ORIGINAL"
	f.request(404, "", "GET", display, nil)
	f.request(404, "admin", "GET", display, nil)
	f.request(404, "bob", "GET", original, nil)
	w := f.request(200, "alice", "GET", original, nil)
	if !bytes.Equal(w.Body.Bytes(), pngData) || w.Header().Get("Cache-Control") != "private, max-age=300" {
		t.Fatal(w.Header())
	}
	f.exec(`INSERT OR IGNORE INTO forum_boards(id,slug,name,description,posting_policy,is_official,status,created_by,created_at,updated_at) VALUES('board_general','general','综合讨论','测试','everyone',0,'active','alice',0,0)`)
	f.exec(`INSERT INTO forum_posts(id,board_id,author_id,title,body_md,review_state,created_at,updated_at) SELECT 'post',id,'alice','test','body','published',0,0 FROM forum_boards WHERE slug='general'`)
	f.exec(`INSERT INTO forum_post_attachment_links(post_id,file_id,created_at) VALUES('post',?,1)`, v["displayFileId"])
	f.request(200, "", "GET", display, nil)
	f.request(404, "", "GET", original, nil)
	f.exec(`DELETE FROM forum_post_attachment_links`)
	f.request(404, "", "GET", display, nil)
	f.exec(`INSERT INTO forum_post_replies(id,post_id,author_id,body_md,created_at,updated_at) VALUES('reply','post','alice','reply',0,0)`)
	f.exec(`INSERT INTO forum_reply_attachment_links(reply_id,file_id,created_at) VALUES('reply',?,1)`, v["displayFileId"])
	f.request(200, "bob", "GET", display, nil)
	f.exec(`UPDATE forum_posts SET review_state='pending_review' WHERE id='post'`)
	f.request(404, "bob", "GET", display, nil)
	second := f.register()
	f.call(200, "alice", "PUT", "/api/attachments/"+second+"/file?usage=cover&draftId=d", pngData)
	f.count(1, `SELECT COUNT(*) FROM draft_attachment_links WHERE usage='cover'`)
}
func TestPublishedRevisionOnly(t *testing.T) {
	f := setup(t)
	id := f.register()
	v := f.call(200, "alice", "PUT", "/api/attachments/"+id+"/file", sample(t, "png", 16))
	display := v["displayUrl"].(string)
	f.exec(`INSERT INTO repositories(id,github_repository_id,full_name,html_url,created_at,updated_at) VALUES('repo','1','test/sample','https://example.invalid',1,1);
 INSERT INTO plugins(id,repository_id,plugin_path,created_at,updated_at) VALUES('p','repo','.',1,1);
 BEGIN;INSERT INTO content_entities(id,content_type,author_id,review_id,created_at) VALUES('review','review','alice','review',1);
 INSERT INTO reviews(id,plugin_id) VALUES('review','p');COMMIT;
 INSERT INTO review_revisions(id,review_id,revision_number,plugin_id,title,body_markdown,plugin_version,dsh_version,submitted_at) VALUES('rev','review',1,'p','标题','正文','{}','{}',1),('later','review',2,'p','标题','正文','{}','{}',2)`)
	f.exec(`INSERT INTO review_revision_attachment_links(review_revision_id,file_id,usage) VALUES('rev',?,'body')`, v["displayFileId"])
	f.request(404, "", "GET", display, nil)
	f.exec(`UPDATE reviews SET published_revision_id='rev' WHERE id='review'`)
	f.request(200, "", "GET", display, nil)
	f.request(404, "bob", "GET", "/media/"+id+"/ORIGINAL", nil)
	f.exec(`UPDATE reviews SET published_revision_id='later' WHERE id='review'`)
	f.request(404, "", "GET", display, nil)
	f.exec(`UPDATE reviews SET published_revision_id='rev' WHERE id='review';UPDATE content_entities SET hidden_at=3,hidden_reason='x',hidden_by='admin',visibility_control_version=1 WHERE id='review'`)
	f.request(404, "", "GET", display, nil)
	f.exec(`UPDATE content_entities SET hidden_at=NULL,hidden_reason=NULL,hidden_by=NULL,withdrawn_at=4,withdrawal_reason='撤回',visibility_control_version=2 WHERE id='review'`)
	f.request(404, "", "GET", display, nil)
	f.request(200, "alice", "GET", display, nil)
}

func TestImageConstraints(t *testing.T) {
	f := setup(t)
	id := f.register()
	base := "/api/attachments/" + id
	pngData := sample(t, "png", 16)
	bomb := bytes.Clone(pngData)
	binary.BigEndian.PutUint32(bomb[16:20], 9000)
	binary.BigEndian.PutUint32(bomb[20:24], 9000)
	binary.BigEndian.PutUint32(bomb[29:33], crc32.ChecksumIEEE(bomb[12:29]))
	for code, data := range map[string][]byte{"decode_failed": []byte("not an image"), "too_many_pixels": bomb, "empty_file": {}} {
		f.call(400, "alice", "PUT", base+"/file", data)
		v := f.call(200, "alice", "GET", base, nil)
		if v["processingState"] != "failed" || v["lastErrorCode"] != code || v["displayFileId"] != nil {
			t.Fatal(v)
		}
	}
	f.call(400, "alice", "PUT", base+"/file", pngData[:len(pngData)-10])
	f.call(400, "alice", "PUT", base+"/file", make([]byte, maxBytes+1))
	f.count(0, `SELECT count(*) FROM attachment_files`)
	for _, format := range []string{"webp", "jpeg"} {
		id = f.register()
		v := f.call(200, "alice", "PUT", "/api/attachments/"+id+"/file", sample(t, format, 2560))
		w := f.request(200, "alice", "GET", v["displayUrl"].(string), nil)
		img, actual, e := image.Decode(w.Body)
		if e != nil || actual != format || img.Bounds().Dx() != 1280 {
			t.Fatalf("decode %s: %v", actual, e)
		}
	}
	bad := filepath.Join(f.MediaDir, "file")
	if err := os.WriteFile(bad, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	f.MediaDir = bad
	f.call(500, "alice", "PUT", base+"/file", pngData)
	if v := f.call(200, "alice", "GET", base, nil); v["lastErrorCode"] != "storage_error" {
		t.Fatal(v)
	}
}
