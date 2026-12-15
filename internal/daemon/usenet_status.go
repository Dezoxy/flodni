package daemon

import (
	"net/http"

	"flodni/internal/promtext"
	"flodni/internal/usenet"
)

// usenetRuntime is written once before the control server and mount start.
type usenetRuntime struct {
	enabled      bool
	library      *usenet.Library
	reason       string
	detail       string
	connections  int
	catalogQuota int64
}

type usenetStatus struct {
	Enabled         bool                 `json:"enabled"`
	Ready           bool                 `json:"ready"`
	ArchiveKeyReady bool                 `json:"archive_key_ready"`
	Degraded        bool                 `json:"degraded"`
	Reason          string               `json:"reason,omitempty"`
	Connections     int                  `json:"connections"`
	Catalog         usenet.CatalogStatus `json:"catalog"`
}

func (u *usenetRuntime) status() usenetStatus {
	if u == nil {
		return usenetStatus{}
	}
	status := usenetStatus{
		Enabled: u.enabled, Ready: u.library != nil, Reason: u.reason,
		Connections: u.connections, Catalog: usenet.CatalogStatus{LimitBytes: u.catalogQuota},
	}
	if u.library != nil {
		status.Catalog = u.library.Status()
		status.ArchiveKeyReady = u.library.ArchiveKeyReady()
		switch {
		case status.Reason != "":
			// Preserve a startup reason if the clear catalog is available.
		case !status.Catalog.UsageKnown:
			status.Reason = "catalog_usage_unverified"
		case status.Catalog.Unloaded > 0:
			status.Reason = "catalog_load_limit"
		case status.Catalog.Locked > 0:
			status.Reason = "archive_catalog_locked"
		case status.Catalog.Invalid > 0:
			status.Reason = "invalid_manifests"
		case status.Catalog.Remnants > 0:
			status.Reason = "catalog_crash_remnants"
		case status.Catalog.UsedBytes >= status.Catalog.LimitBytes:
			status.Reason = "catalog_quota_reached"
		}
	}
	status.Degraded = status.Reason != ""
	return status
}

func (u *usenetRuntime) writeUnavailable(w http.ResponseWriter) {
	if u != nil && u.enabled {
		http.Error(w, "Usenet unavailable", http.StatusServiceUnavailable)
		return
	}
	http.Error(w, "Usenet disabled", http.StatusNotFound)
}

func (u *usenetRuntime) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, u.status())
}

func collectUsenetProm(w *promtext.Writer) {
	var u *usenetRuntime
	if app != nil {
		u = app.usenet
	}
	s := u.status()
	w.Gauge("flodni_usenet_enabled", "Whether Usenet is configured.", promSample(int64(boolToInt(s.Enabled))))
	w.Gauge("flodni_usenet_ready", "Whether the local Usenet catalog and provider configuration are ready.", promSample(int64(boolToInt(s.Ready))))
	w.Gauge("flodni_usenet_degraded", "Whether Usenet has a startup, catalog or quota issue.", promSample(int64(boolToInt(s.Degraded))))
	w.Gauge("flodni_usenet_catalog_releases", "Valid Usenet catalog releases.", promSample(s.Catalog.Releases))
	w.Gauge("flodni_usenet_catalog_invalid_manifests", "Invalid Usenet manifest entries skipped on startup.", promSample(s.Catalog.Invalid))
	w.Gauge("flodni_usenet_catalog_unloaded_manifests", "Usenet manifest entries left unopened at the absolute startup limit.", promSample(s.Catalog.Unloaded))
	w.Gauge("flodni_usenet_catalog_crash_remnants", "Usenet catalog temporary names found on startup.", promSample(s.Catalog.Remnants))
	w.Gauge("flodni_usenet_catalog_used_bytes", "Known bytes in regular Usenet manifest files and temporary remnants.", promSample(s.Catalog.UsedBytes))
	w.Gauge("flodni_usenet_catalog_limit_bytes", "Configured Usenet catalog byte limit.", promSample(s.Catalog.LimitBytes))
}
