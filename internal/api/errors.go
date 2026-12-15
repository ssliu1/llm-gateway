package api

import (
	"encoding/json"
	"net/http"
)

// writeError writes an OpenAI-style error body so existing OpenAI SDKs can parse it.
func writeError(w http.ResponseWriter, status int, errType, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": errType, "code": code},
	})
}
