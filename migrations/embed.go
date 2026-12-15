// Package migrations embeds the SQL migration files into the binary; they run in file-name order at startup.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
