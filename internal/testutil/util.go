package testutil

import "strings"

// sanitize turns a test name into a valid database-name fragment.
func sanitize(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 50 {
		out = out[:50]
	}
	return out
}

// replaceDB swaps the database name in a DSN (user:pass@tcp(host:port)/db?params).
func replaceDB(dsn, old, new string) string {
	return strings.Replace(dsn, "/"+old, "/"+new, 1)
}
