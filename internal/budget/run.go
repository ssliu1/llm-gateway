package budget

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// RunHash says which task a call belongs to, so that all calls of one task get the same hash. It returns "" if there is
// nothing to go by.
//
//   - runID is the X-Run-Id header. If the app sends it, nothing else counts.
//   - Otherwise it is the first user message. An agent sends the whole conversation with every call, so that message
//     stays the same while the rest grows. The system prompt is left out: many apps build it again for every call, often
//     with the current time in it.
//
// The key id is part of the hash, so two keys never share a task. The text itself is not stored anywhere.
func RunHash(keyID int64, runID string, messages json.RawMessage) string {
	if runID != "" {
		return hash(keyID, "id", []byte(runID))
	}
	if first := firstUserMessage(messages); first != nil {
		return hash(keyID, "message", first)
	}
	return ""
}

func hash(keyID int64, kind string, data []byte) string {
	sum := sha256.Sum256(append(fmt.Appendf(nil, "%d:%s:", keyID, kind), data...))
	return hex.EncodeToString(sum[:16])
}

// firstUserMessage returns the content of the first user message in a fixed notation, so spaces and the order of fields
// make no difference. It stops reading there: the conversation after it can be long.
func firstUserMessage(messages json.RawMessage) []byte {
	dec := json.NewDecoder(bytes.NewReader(messages))
	if t, err := dec.Token(); err != nil || t != json.Delim('[') {
		return nil
	}
	for dec.More() {
		var m struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		}
		if dec.Decode(&m) != nil {
			return nil // the provider will refuse such a request
		}
		if m.Role == "user" && m.Content != nil {
			b, _ := json.Marshal(m.Content) // sorts the fields
			return b
		}
	}
	return nil
}
