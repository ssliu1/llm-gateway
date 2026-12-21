package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/ssliu1/llm-gateway/internal/auth"
)

// writeError writes an OpenAI-style error body so existing OpenAI SDKs can parse it.
func writeError(w http.ResponseWriter, status int, errType, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": errType, "code": code},
	})
}

// writeAuthError answers a request whose API key was refused and returns the status: 403 for a disabled key, 401 for
// a missing or unknown one.
func writeAuthError(w http.ResponseWriter, err error) int {
	status := http.StatusUnauthorized
	if errors.Is(err, auth.ErrDisabled) {
		status = http.StatusForbidden
	}
	writeError(w, status, "authentication_error", "invalid_api_key", err.Error())
	return status
}
