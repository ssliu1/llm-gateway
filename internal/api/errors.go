package api

import (
	"encoding/json"
	"net/http"
)

// writeError 输出 OpenAI 风格的错误体，这样现有的 OpenAI SDK 能直接解析。
func writeError(w http.ResponseWriter, status int, errType, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": errType, "code": code},
	})
}
