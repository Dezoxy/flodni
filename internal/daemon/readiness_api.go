package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"unicode/utf8"

	"flodni/internal/apiauth"
)

func readinessHandler(enabled bool, tokens *apiauth.Tokens, check func(context.Context, readinessTarget) string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !enabled || tokens.Mode() != apiauth.ModeScoped {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if id, ok := apiauth.IdentityFrom(r.Context()); !ok || !id.Scopes.Has(apiauth.ScopeLibrary) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var target readinessTarget
		if !decodeReadinessTarget(http.MaxBytesReader(w, r.Body, 4096), &target) || !target.valid() {
			http.Error(w, "invalid readiness request", http.StatusBadRequest)
			return
		}
		outcome := check(r.Context(), target)
		switch outcome {
		case "sampled", "busy", "timeout", "mismatch", "unavailable":
		case "playback_guard", "missing_header", "helper_failure":
			w.Header().Set("X-Flodni-Readiness-Reason", outcome)
			outcome = "unavailable"
		default:
			outcome = "unavailable"
		}
		writeJSON(w, http.StatusOK, map[string]string{"outcome": outcome})
	}
}

// Require each exact key once. Decoding straight into a struct would allow
// case-insensitive keys and silently replace an earlier value.
func decodeReadinessTarget(body io.Reader, target *readinessTarget) bool {
	raw, err := io.ReadAll(body)
	if err != nil || !utf8.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return false
	}
	fields := map[string]any{
		"hash": &target.Hash, "file_index": &target.FileIndex,
		"size": &target.Size, "fuse_path": &target.FusePath,
	}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || fields[key] == nil || dec.Decode(fields[key]) != nil {
			return false
		}
		delete(fields, key)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') || len(fields) != 0 {
		return false
	}
	_, err = dec.Token()
	return err == io.EOF
}
