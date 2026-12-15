// Package auth 负责 API Key 的生成、哈希和校验。
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/ssliu1/llm-gateway/internal/config"
)

var (
	ErrMissingKey = errors.New("缺少 Authorization: Bearer <key>")
	ErrInvalidKey = errors.New("API key 无效")
	ErrDisabled   = errors.New("API key 已禁用")
)

// Hash 返回明文 key 的 SHA-256 十六进制。库里只存哈希，泄露数据库也拿不到可用的 key。
// 这里不需要 bcrypt 这类慢哈希：key 是 128 位随机数，不是用户设的弱口令，没法被字典攻击。
func Hash(plain string) string {
	h := sha256.Sum256([]byte(plain))
	return hex.EncodeToString(h[:])
}

// Generate 生成一个新 key，返回明文（只在创建时展示一次）、哈希和便于辨认的前缀。
func Generate() (plain, hash, prefix string, err error) {
	b := make([]byte, 16)
	if _, err = rand.Read(b); err != nil {
		return "", "", "", fmt.Errorf("生成随机数: %w", err)
	}
	plain = "sk-gw-" + hex.EncodeToString(b)
	return plain, Hash(plain), plain[:10], nil
}

// Authenticate 从 Authorization 头解析 key，并在内存快照里查找，不访问数据库。
func Authenticate(snap *config.Snapshot, authHeader string) (*config.APIKey, error) {
	const p = "Bearer "
	if !strings.HasPrefix(authHeader, p) {
		return nil, ErrMissingKey
	}
	plain := strings.TrimSpace(authHeader[len(p):])
	if plain == "" {
		return nil, ErrMissingKey
	}
	k, ok := snap.Keys[Hash(plain)]
	if !ok {
		return nil, ErrInvalidKey
	}
	if k.Disabled {
		return nil, ErrDisabled
	}
	return k, nil
}
