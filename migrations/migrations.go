// Package migrations embeds the ordered, versioned SQL migrations that define
// the pgengram schema. A host application may apply them with its own
// upgrade process or through internal/migrate.
package migrations

import "embed"

// Files holds every NNN_name.sql migration in this directory.
//
//go:embed *.sql
var Files embed.FS
