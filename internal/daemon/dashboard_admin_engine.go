package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	sets "flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"
)

// Use the same explicit fields for both directions. The engine's complete
// settings can contain a keyed blocklist URL and certificate paths.
func dashboardEngineFields(s *sets.BTSets) map[string]any {
	return map[string]any{
		"CacheSize": &s.CacheSize, "ReaderReadAHead": &s.ReaderReadAHead,
		"UseDisk": &s.UseDisk, "TorrentsSavePath": &s.TorrentsSavePath,
		"ConnectionsLimit": &s.ConnectionsLimit, "TorrentDisconnectTimeout": &s.TorrentDisconnectTimeout,
		"DownloadRateLimit": &s.DownloadRateLimit, "UploadRateLimit": &s.UploadRateLimit,
		"PeersListenPort": &s.PeersListenPort, "RetrackersMode": &s.RetrackersMode,
		"EnableIPv6": &s.EnableIPv6, "ForceEncrypt": &s.ForceEncrypt,
		"DisableDHT": &s.DisableDHT, "DisablePEX": &s.DisablePEX,
		"DisableTCP": &s.DisableTCP, "DisableUTP": &s.DisableUTP,
		"DisableUpload": &s.DisableUpload, "EnableDebug": &s.EnableDebug,
		"ResponsiveMode": &s.ResponsiveMode, "AdaptiveShield": &s.AdaptiveShield,
	}
}

// dashboardAdmin already checked the size and JSON framing. Reject repeated
// keys and nulls, which otherwise silently leave a destination unchanged.
func engineObject(r io.Reader, limit int) map[string]json.RawMessage {
	dec := json.NewDecoder(r)
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	out := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || len(out) >= limit || out[key] != nil || dec.Decode(&value) != nil || string(value) == "null" {
			return nil
		}
		out[key] = value
	}
	return out
}

var errEngineInput = errors.New("invalid engine settings")

func handleDashboardEngine(w http.ResponseWriter, r *http.Request) {
	args := engineObject(r.Body, 3)
	var action string
	if json.Unmarshal(args["action"], &action) != nil {
		http.Error(w, errEngineInput.Error(), http.StatusBadRequest)
		return
	}
	if action == "get" && len(args) == 1 {
		s := sets.Snapshot()
		if s == (sets.BTSets{}) {
			http.Error(w, "settings unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(dashboardEngineFields(&s))
		return
	}
	var force bool
	if raw, ok := args["force"]; ok {
		if json.Unmarshal(raw, &force) != nil {
			http.Error(w, errEngineInput.Error(), http.StatusBadRequest)
			return
		}
		delete(args, "force")
	}
	values := engineObject(bytes.NewReader(args["sets"]), 20)
	if action != "set" || len(args) != 2 || values == nil {
		http.Error(w, errEngineInput.Error(), http.StatusBadRequest)
		return
	}
	err := torr.UpdateSettings(force, func(next *sets.BTSets) error {
		fields := dashboardEngineFields(next)
		if len(values) != len(fields) {
			return errEngineInput
		}
		for key, dst := range fields {
			if json.Unmarshal(values[key], dst) != nil {
				return errEngineInput
			}
		}
		if next.UseDisk && strings.TrimSpace(next.TorrentsSavePath) == "" {
			return errEngineInput
		}
		if next.PeersListenPort < 0 || next.PeersListenPort > 65535 {
			return errEngineInput
		}
		return nil
	})
	var refused *torr.RestartRefused
	switch {
	case err == nil:
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, errEngineInput):
		http.Error(w, errEngineInput.Error(), http.StatusBadRequest)
	case errors.As(err, &refused):
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": refused.Error(), "fields": refused.Fields, "sessions": refused.Sessions,
		})
	default:
		http.Error(w, "settings unavailable", http.StatusServiceUnavailable)
	}
}
