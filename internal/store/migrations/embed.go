// Package migrations embeds the SQL migration files.
package migrations

import "embed"

// FS contains all migration files (NNNN_name.up.sql / .down.sql).
//
//go:embed *.sql
var FS embed.FS
