// Package schema embeds the ordered SQLite migration history.
package schema

import "embed"

//go:embed *.sql
var Files embed.FS
