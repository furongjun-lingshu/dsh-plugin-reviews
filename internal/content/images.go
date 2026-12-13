package content

import (
	"database/sql"
	"regexp"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	markdowntext "github.com/yuin/goldmark/text"
)

var imageParser = goldmark.New(goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.Linkify)).Parser()
var displayPath = regexp.MustCompile(`^/media/([a-zA-Z0-9_-]+)/DISPLAY(?:[?#].*)?$`)

// Only an actual Markdown image grants public read access. A URL in a code
// example, a link, or an unused draft attachment must not grant that access.
func bodyImages(body string) []string {
	if !strings.Contains(body, "/media/") {
		return nil
	}
	tree := imageParser.Parse(markdowntext.NewReader([]byte(body)))
	seen := map[string]bool{}
	var ids []string
	ast.Walk(tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if img, ok := n.(*ast.Image); ok && entering {
			if m := displayPath.FindSubmatch(img.Destination); m != nil {
				id := string(m[1])
				if !seen[id] {
					seen[id] = true
					ids = append(ids, id)
				}
			}
		}
		return ast.WalkContinue, nil
	})
	return ids
}

// Normal uploads do not create draft_attachment_links. Validate ownership and
// the verified display variant in the same transaction that freezes the text.
func snapshotImages(tx *sql.Tx, draftID, revisionID, user string, ids []string) error {
	if _, err := tx.Exec(`INSERT INTO review_revision_attachment_links(review_revision_id,file_id,usage)
 SELECT ?,file_id,'cover' FROM draft_attachment_links WHERE draft_id=? AND usage='cover'`, revisionID, draftID); err != nil {
		return err
	}
	for _, id := range ids {
		res, err := tx.Exec(`INSERT INTO review_revision_attachment_links(review_revision_id,file_id,usage)
 SELECT ?,f.id,'body' FROM attachments a
 JOIN attachment_files f ON f.attachment_id=a.id AND f.variant_key='DISPLAY' AND f.variant_role='display'
 JOIN attachment_blobs b ON b.file_id=f.id AND b.content_hash=f.content_hash AND b.byte_size=f.byte_size
 WHERE a.id=? AND a.uploaded_by=? AND a.processing_state='ready' AND f.processing_state='ready'
 AND b.storage_key='attachments/'||a.id||'/DISPLAY'`, revisionID, id, user)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return field("bodyMarkdown", "正文图片尚未就绪或不可使用，请检查后重新提交。")
		}
	}
	return nil
}
