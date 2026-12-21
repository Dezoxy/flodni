package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"

	"flodni/internal/apiauth"
)

const (
	dashboardAdminConfig = "/api/dashboard/admin/config"
	dashboardAdminEngine = "/api/dashboard/admin/engine"
)

// The control gate has already checked the assertion and ambient CSRF rules.
// Even an open control port must never serve these routes without that proof.
// A bearer or cookie named "jwt" is not proof of proxy authentication.
func dashboardAdmin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, _ := apiauth.IdentityFrom(r.Context())
		if !id.ProxyEmailAllowed || !id.Scopes.Has(apiauth.ScopeAdmin) {
			authRefusals.Observe(r.Pattern, apiauth.ScopeAdmin, apiauth.ReasonScope)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !apiauth.Known(apiauth.Control, r.Method, r.Pattern) {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if restartRequested.Load() {
			http.Error(w, "restarting", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && (r.Pattern == dashboardAdminConfig || r.Pattern == dashboardAdminEngine) {
			const limit = 1 << 20
			body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
			if len(body) > limit {
				http.Error(w, "settings too large", http.StatusRequestEntityTooLarge)
				return
			}
			if err != nil || !json.Valid(body) || bytes.TrimSpace(body)[0] != '{' {
				http.Error(w, "invalid settings", http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		next(w, r)
	}
}
