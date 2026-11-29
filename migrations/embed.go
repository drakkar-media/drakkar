// Package migrations embeds the SQL schema migrations into the binary, so
// a Drakkar binary no longer depends on a migrations/ directory next to its
// working directory.
package migrations

import "embed"

// FS holds every *.sql migration file in this directory.
//
//go:embed *.sql
var FS embed.FS
