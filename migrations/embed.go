// Package migrations embeds the SQL migrations so the server binary can apply
// them without files on disk (`server migrate up`).
package migrations

import "embed"

// FS holds every *.sql migration, applied in filename order by goose.
//
//go:embed *.sql
var FS embed.FS
