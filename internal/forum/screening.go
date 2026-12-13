package forum

import (
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"

	"review/internal/core"
)

var (
	imageRE    = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	linkRE     = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	codeRE     = regexp.MustCompile("(?s)```.*?```")
	markupRE   = regexp.MustCompile(`[#>*_~-]`)
	externalRE = regexp.MustCompile(`(?i)(https?://|www\.)[^\s\p{Z})）]+`)
	capsRE     = regexp.MustCompile(`^[A-Z0-9\s\p{Z}!?.,;:'"()\-]+$`)
)

func excerpt(md string, limit int) string {
	plain := codeRE.ReplaceAllString(md, " ")
	plain = imageRE.ReplaceAllString(plain, " ")
	plain = linkRE.ReplaceAllString(plain, "$1")
	plain = strings.Join(strings.Fields(markupRE.ReplaceAllString(plain, " ")), " ")
	units := 0
	for i, r := range plain {
		units += utf16.RuneLen(r)
		if units > limit {
			return plain[:i] + "…"
		}
	}
	return plain
}

const defaults = "加微信,代开发票,办证,刷单,博彩,菠菜,色情,约炮"

func screen(title, body, words string) (string, string) {
	title, body = strings.TrimSpace(title), strings.TrimSpace(body)
	if title == "" && body == "" {
		return "empty_content", "标题与正文都是空的。"
	}
	n := len(externalRE.FindAllStringIndex(imageRE.ReplaceAllString(body, " "), -1))
	if n > 3 {
		return "excessive_links", fmt.Sprintf("正文里有 %d 个外部链接，超过 3 个的上限。", n)
	}
	if strings.TrimSpace(strings.ReplaceAll(words, ",", "")) == "" {
		words = defaults
	}
	content := strings.ToLower(title + "\n" + body)
	for _, word := range strings.Split(words, ",") {
		word = strings.ToLower(strings.TrimSpace(word))
		if word != "" && strings.Contains(content, word) {
			return "banned_word", "内容包含被禁止的关键词。"
		}
	}
	if length(title) >= 8 && capsRE.MatchString(title) {
		return "all_caps_title", "标题全是英文大写字母，疑似刷屏。"
	}
	var last rune
	run := 0
	for _, ch := range title + "\n" + body {
		if ch > 0xffff || ch == '\n' || ch == '\r' || ch == '\u2028' || ch == '\u2029' {
			run = 0
			continue
		}
		if last != ch {
			run = 0
		}
		last = ch
		run++
		if run > 15 {
			return "repeated_chars", "有连续超过 15 个相同字符。"
		}
	}
	return "", ""
}

// Every create and edit updates review_state and appends a screening row in
// the caller's transaction, never publishing a clean revision by default.
func recordPost(tx *sql.Tx, r *core.Request, id, boardID, title, body string, now int64, create bool) (bool, error) {
	words, err := setting(tx, "forum.banned_words", defaults)
	if err != nil {
		return false, err
	}
	rule, detail := screen(title, body, words)
	state, verdict := "published", "passed"
	if rule != "" {
		state, verdict = "pending_review", "blocked"
	}
	if create {
		_, err = tx.Exec(`INSERT INTO forum_posts(id,board_id,author_id,title,body_md,review_state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?)`, id, boardID, r.UserID, title, body, state, now, now)
	} else {
		_, err = tx.Exec(`UPDATE forum_posts SET title=?,body_md=?,review_state=?,updated_at=?,edited_at=? WHERE id=?`, title, body, state, now, now, id)
	}
	if err != nil {
		return false, err
	}
	_, err = tx.Exec(`INSERT INTO forum_post_screenings(id,post_id,rule,verdict,detail,created_at) VALUES(?,?,?,?,?,?)`, core.ID(), id, rule, verdict, detail, now)
	return rule != "", err
}
