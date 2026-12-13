package content

import (
	"bytes"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"review/internal/media"
)

func TestBodyImagePublication(t *testing.T) {
	f := setup(t)
	media.Register(f.a)
	t.Setenv("DSH_REVIEW_CONTENT_SCREEN", "basic")
	d := f.call("author", "POST", "drafts", M{"requestKey": "new", "pluginId": f.plugin}, 201)
	id := text(d["draftId"])
	other := f.call("other", "POST", "drafts", M{"requestKey": "new"}, 201)
	var pix bytes.Buffer
	if err := png.Encode(&pix, image.NewNRGBA(image.Rect(0, 0, 32, 32))); err != nil {
		t.Fatal(err)
	}
	upload := func(user, draft, usage string) string {
		t.Helper()
		a := f.call(user, "POST", "drafts/"+draft+"/attachments", M{"originalFilename": "test.png", "usage": usage}, 201)
		attachment := text(a["attachmentId"])
		if usage == "pending" {
			return "/media/" + attachment + "/DISPLAY"
		}
		req := httptest.NewRequest("PUT", "/api/attachments/"+attachment+"/file?usage="+usage+"&draftId="+draft, bytes.NewReader(pix.Bytes()))
		req.AddCookie(&http.Cookie{Name: f.a.CookieName(), Value: user})
		rec := httptest.NewRecorder()
		f.a.ServeHTTP(rec, req)
		var resp struct{ Data struct{ DisplayURL string } }
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || rec.Code != 200 || resp.Data.DisplayURL == "" {
			t.Fatal(rec.Code, err, rec.Body.String())
		}
		return resp.Data.DisplayURL
	}
	read := func(path string, status int) {
		t.Helper()
		rec := httptest.NewRecorder()
		f.a.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != status || status == 200 && !strings.HasPrefix(rec.Header().Get("Content-Type"), "image/") {
			t.Fatalf("anonymous GET %s got %d want %d", path, rec.Code, status)
		}
	}
	body := upload("author", id, "body")
	cover := upload("author", id, "cover")
	unused := upload("author", id, "body")
	foreign := upload("other", text(other["draftId"]), "body")
	pending := upload("author", id, "pending")
	read(body, 404)
	read(cover, 404)
	b := submissionBody(id)
	for _, url := range []string{foreign, pending} {
		b["bodyMarkdown"] = longBody + "\n\n![错误图片](" + url + ")"
		require(t, f.call("author", "PATCH", "drafts", b, 400), "code", "input_invalid")
		f.want("0", `SELECT count(*) FROM review_revision_attachment_links`)
		f.want("0", `SELECT count(*) FROM review_revisions`)
	}
	b["bodyMarkdown"] = longBody + "\n\n![展示](" + body + ") ![第二次][same]\n\n[same]: " + body + "\n\n`![示例](" + unused + ")` [普通链接](" + unused + ") ![外站](https://example.invalid" + unused + ")"
	out := f.call("author", "PATCH", "drafts", b, 202)
	sub := text(out["submissionId"])
	f.want("1", `SELECT count(*) FROM review_revision_attachment_links WHERE usage='body'`)
	f.want("1", `SELECT count(*) FROM review_revision_attachment_links WHERE usage='cover'`)
	read(body, 404)
	f.process("review_check", sub, "")
	read(body, 404)
	f.process("review_publish", sub, "")
	read(body, 200)
	read(cover, 200)
	read(unused, 404)
	read(foreign, 404)
	read(strings.Replace(body, "/DISPLAY", "/ORIGINAL", 1), 404)
	edit := f.call("author", "POST", "reviews/"+text(out["reviewId"])+"/edit-draft", nil, 200)
	newBody := submissionBody(text(edit["draftId"]))
	second := f.call("author", "PATCH", "drafts", newBody, 202)
	next := text(second["submissionId"])
	read(body, 200)
	f.process("review_check", next, "")
	f.process("review_publish", next, "")
	read(body, 404)
}
