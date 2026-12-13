// Package migrations embeds the original, ordered SQLite migration history.
package migrations

import "embed"

//go:embed *.sql
var Files embed.FS
