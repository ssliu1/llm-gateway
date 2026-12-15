package config

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/ssliu1/llm-gateway/internal/crypto"
)

// EncryptLegacySecrets encrypts provider credentials that were stored as plaintext by v0.1-v0.3.
// It is idempotent and returns how many rows were converted.
func EncryptLegacySecrets(ctx context.Context, db *sql.DB, c *crypto.Cipher) (int, error) {
	rows, err := db.QueryContext(ctx, "SELECT id, secret_enc FROM providers WHERE secret_enc IS NOT NULL AND secret_enc <> ''")
	if err != nil {
		return 0, fmt.Errorf("read provider credentials: %w", err)
	}
	type item struct {
		id     int64
		secret string
	}
	var todo []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.secret); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scan provider credential: %w", err)
		}
		if !crypto.IsEncrypted(it.secret) {
			todo = append(todo, it)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, it := range todo {
		enc, err := c.Encrypt(it.secret)
		if err != nil {
			return 0, err
		}
		if _, err := db.ExecContext(ctx, "UPDATE providers SET secret_enc = ? WHERE id = ?", enc, it.id); err != nil {
			return 0, fmt.Errorf("store encrypted credential of provider %d: %w", it.id, err)
		}
	}
	return len(todo), nil
}
