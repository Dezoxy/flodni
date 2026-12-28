package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

const maxAdminBody = 1 << 20

var (
	// A proxy-specific header cannot double as an HTTP control header.
	assertionHeader  = regexp.MustCompile(`^(Cf-Access-Jwt-Assertion|X-([A-Za-z0-9]+-)*(Jwt|Assertion))$`)
	compactAssertion = regexp.MustCompile(`^[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]+\.[a-zA-Z0-9_-]+$`)
)

func adminConfigured() bool {
	return os.Getenv("DASHBOARD_ADMIN_ORIGIN") != "" && os.Getenv("DASHBOARD_ADMIN_ASSERTION_HEADER") != ""
}

type adminGateway struct {
	origin, header, target string
	client                 *http.Client
	slots                  chan struct{}
}

func registerAdmin(mux *http.ServeMux, core *source) error {
	origin := os.Getenv("DASHBOARD_ADMIN_ORIGIN")
	header := http.CanonicalHeaderKey(os.Getenv("DASHBOARD_ADMIN_ASSERTION_HEADER"))
	if origin == "" && header == "" {
		return nil
	}
	if core == nil || !strings.HasPrefix(origin, "https://") || strings.TrimSuffix(sourceOrigin(origin), ":443") != origin ||
		len(header) > 128 || !assertionHeader.MatchString(header) || strings.HasPrefix(header, "X-Forwarded-") {
		return errors.New("invalid Dashboard administration configuration or missing Core source")
	}
	// Reuse the bounded transport, never Core's viewer bearer credential.
	slots := make(chan struct{}, sourceConcurrency)
	for _, route := range []struct{ method, name string }{
		{"GET", "access"}, {"GET", "config"}, {"POST", "config"}, {"POST", "engine"}, {"POST", "restart"},
	} {
		mux.Handle(route.method+" /api/admin/"+route.name, &adminGateway{
			origin: origin, header: header, target: core.origin + "/api/dashboard/admin/" + route.name,
			client: core.client, slots: slots,
		})
	}
	return nil
}

// The outer viewer gate stays GET-only unless a fixed POST route was
// explicitly registered. Authorization is checked on every request.
func adminPost(app http.Handler, r *http.Request) bool {
	mux, ok := app.(*http.ServeMux)
	if !ok || r.Method != http.MethodPost {
		return false
	}
	handler, _ := mux.Handler(r)
	_, ok = handler.(*adminGateway)
	return ok
}

func jsonContent(h http.Header) bool {
	if len(h.Values("Content-Type")) != 1 || len(h.Values("Content-Encoding")) != 0 {
		return false
	}
	kind, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	return err == nil && kind == "application/json" && (len(params) == 0 || len(params) == 1 && strings.EqualFold(params["charset"], "utf-8"))
}

func adminJSON(data []byte) fields {
	if !utf8.Valid(data) || !json.Valid(data) {
		return nil
	}
	return object(data)
}

func (a *adminGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// This only checks framing. Core verifies the signed identity and the
	// administrator list afresh, including on the access probe.
	assertions := r.Header.Values(a.header)
	if "https://"+r.Host != a.origin || len(assertions) != 1 || len(assertions[0]) > 16<<10 ||
		!compactAssertion.MatchString(assertions[0]) {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return
	}
	select {
	case a.slots <- struct{}{}:
		defer func() { <-a.slots }()
	default:
		http.Error(w, "Administration unavailable", http.StatusBadGateway)
		return
	}
	body, engineGet, ok := a.adminBody(w, r)
	if !ok {
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, a.target, body)
	if err == nil {
		req.Header.Set(a.header, assertions[0])
		if compareSettings(r) {
			req.Header.Set("X-Flodni-Settings", "compare")
		}
		if r.Method == http.MethodPost {
			// Core independently enforces ambient-credential checks against
			// its own authority after Dashboard checked the public origin.
			req.Header.Set("Origin", "https://"+req.URL.Host)
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set("Content-Type", "application/json")
		}
		if res, err := a.client.Do(req); err == nil {
			defer func() { _ = res.Body.Close() }()
			if adminReply(w, r, res, assertions[0], engineGet) {
				return
			}
		}
	}
	http.Error(w, "Administration unavailable", http.StatusBadGateway)
}

// A nil reader leaves a GET body empty. The engine read and write actions
// use the same POST route but have different success response shapes.
func (a *adminGateway) adminBody(w http.ResponseWriter, r *http.Request) (body io.Reader, engineGet, ok bool) {
	if r.Method != http.MethodPost {
		return nil, false, true
	}

	if r.Header.Get("Origin") != a.origin || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		http.Error(w, "Forbidden", http.StatusForbidden)
		return nil, false, false
	}
	if !jsonContent(r.Header) {
		http.Error(w, "Expected JSON", http.StatusUnsupportedMediaType)
		return nil, false, false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxAdminBody+1))
	if len(raw) > maxAdminBody {
		http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
		return nil, false, false
	}
	payload := adminJSON(raw)
	if err != nil || payload == nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return nil, false, false
	}
	if r.URL.Path == "/api/admin/engine" {
		// Do not let a case-insensitive decoder see a different action.
		for key := range payload {
			if key != "action" && strings.EqualFold(key, "action") {
				http.Error(w, "Invalid request", http.StatusBadRequest)
				return nil, false, false
			}
		}
		action, _ := read[string](payload["action"])
		if action != "get" && action != "set" {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return nil, false, false
		}
		engineGet = action == "get"
	}
	return bytes.NewReader(raw), engineGet, true
}

func validAdminSettings(path string, result fields, engineGet bool) bool {
	if engineGet {
		// Only the editable projection may cross this boundary. In particular,
		// refuse the engine's full settings, which can include a keyed URL.
		for key := range result {
			switch key {
			case "CacheSize", "ReaderReadAHead", "UseDisk", "TorrentsSavePath",
				"ConnectionsLimit", "DownloadRateLimit", "UploadRateLimit", "TorrentDisconnectTimeout",
				"PeersListenPort", "RetrackersMode", "EnableIPv6", "DisableDHT", "DisablePEX",
				"DisableTCP", "DisableUTP", "DisableUpload", "ForceEncrypt", "ResponsiveMode",
				"AdaptiveShield", "EnableDebug":
			default:
				return false
			}
		}
	}
	if path == "/api/admin/config" {
		// Require the redacted Core shape before releasing any settings.
		if string(result["api_token"]) != `""` || string(object(result["plex"])["token"]) != `""` ||
			result["auth_jwt"] != nil || string(result["auth_tokens_file"]) != `""` {
			return false
		}
	}
	return true
}

func compareSettings(r *http.Request) bool {
	mode := r.Header.Values("X-Flodni-Settings")
	return r.Method == "GET" && r.URL.Path == "/api/admin/config" && len(mode) == 1 && mode[0] == "compare"
}

// The comparison can never carry a URL, a credential or arbitrary text,
// even from a newer Core. Validate exact keys and scalar types throughout.
func validComparison(raw json.RawMessage) bool {
	if len(raw) > 8<<10 {
		return false
	}
	value := object(raw)
	_, goStorm := read[bool](value["gostorm_url_env"])
	_, plex := read[bool](value["plex_url_env"])
	rows := object(value["fields"])
	if len(value) != 3 || !goStorm || !plex || len(rows) == 0 {
		return false
	}
	for key, raw := range rows {
		row := object(raw)
		saved, _ := read[string](row["saved_source"])
		source, _ := read[string](row["source"])
		if len(row) != 4 || (saved != "file" && saved != "default") ||
			(source != "file" && source != "default" && source != "env") {
			return false
		}
		if source == "env" && key != "master_concurrency_limit" && key != "read_ahead_budget_mb" && key != "log_level" {
			return false
		}
		for _, field := range []string{"saved", "running"} {
			switch key {
			case "master_concurrency_limit", "read_ahead_budget_mb", "streaming_threshold_kb", "metrics_port",
				"disk_warmup_quota_gb", "plex.library_id", "plex.tv_library_id":
				if n, ok := read[int64](row[field]); !ok || n < -(1<<53-1) || n > 1<<53-1 {
					return false
				}
			case "hide_embedded_subtitles", "persist_subtitle_plans", "prepare_subtitle_plans_on_add", "warm_catchup_evict_never_played":
				if _, ok := read[bool](row[field]); !ok {
					return false
				}
			case "log_level":
				level, _ := read[string](row[field])
				if level != "INFO" && level != "DEBUG" && (field == "running" || level != "WARN" && level != "ERROR" && level != "Other") {
					return false
				}
			default:
				return false
			}
		}
	}
	return true
}

// Never relay a challenge, redirect, diagnostic or response header from Core.
func adminReply(w http.ResponseWriter, r *http.Request, res *http.Response, assertion string, engineGet bool) bool {
	switch res.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		http.Error(w, "Forbidden", http.StatusForbidden)
		return true
	case http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge:
		http.Error(w, "Request refused", res.StatusCode)
		return true
	}
	if r.URL.Path == "/api/admin/access" && res.StatusCode == http.StatusNoContent {
		w.WriteHeader(http.StatusNoContent)
		return true
	}
	if r.URL.Path == "/api/admin/access" || res.StatusCode != http.StatusOK || res.ContentLength > maxAdminBody {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxAdminBody+1))
	if err != nil || len(data) > maxAdminBody {
		return false
	}
	if r.Method == http.MethodPost && !engineGet && r.URL.Path != "/api/admin/restart" {
		if len(data) != 0 {
			return false
		}
		w.WriteHeader(http.StatusOK)
		return true
	}
	if !jsonContent(res.Header) || bytes.Contains(data, []byte(assertion)) {
		return false
	}
	result := adminJSON(data)
	if result == nil || !validAdminSettings(r.URL.Path, result, engineGet) {
		return false
	}
	if r.URL.Path == "/api/admin/config" {
		// A malformed optional extension must not disable the original form.
		strip := false
		for key := range result {
			if strings.EqualFold(key, "effective_settings") && (key != "effective_settings" || !compareSettings(r) || !validComparison(result[key])) {
				delete(result, key)
				strip = true
			}
		}
		if strip {
			delete(result, "effective_settings")
			data, err = json.Marshal(result)
			if err != nil || len(data) > maxAdminBody || bytes.Contains(data, []byte(assertion)) {
				return false
			}
		}
	}
	if r.URL.Path == "/api/admin/restart" {
		if ok, _ := read[bool](result["ok"]); !ok {
			return false
		}
		data = []byte(`{"ok":true}`)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
	return true
}
