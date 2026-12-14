package daemon

import "flodni/internal/promtext"

func collectSubtitlePass(w *promtext.Writer) {
	s := subtitlePassStatus{State: "disabled"}
	if app != nil {
		if p := app.subtitlePass.Load(); p != nil {
			s = p.status()
		} else if cfg := gc(); cfg != nil && cfg.SubtitlePlanMaintenance {
			s.State = "unavailable"
		}
	}
	writeSubtitlePassMetrics(w, s)
}

// These gauges describe one replaceable snapshot. A scrape neither walks
// the library nor reads the checkpoint. Only fixed labels reach Prometheus,
// even if a checkpoint contains a value this binary does not recognize.
func writeSubtitlePassMetrics(w *promtext.Writer, s subtitlePassStatus) {
	flags := func(label, current string, names ...string) []promtext.Sample {
		series := make([]promtext.Sample, 0, len(names))
		for _, name := range names {
			series = append(series, promSample(int64(boolToInt(current == name)), lbl(label, name)))
		}
		return series
	}
	w.Gauge("flodni_subtitle_pass_state", "State of the explicit library preparation job.",
		flags("state", s.State, "disabled", "unavailable", "idle", "running", "paused", "stopped", "completed", "failed")...)
	w.Gauge("flodni_subtitle_pass_phase", "Current or last requested library preparation phase.",
		flags("phase", s.Phase, "dry-run", "verified-local", "bounded-fetch", "verify")...)
	w.Gauge("flodni_subtitle_pass_reason", "Reason for an interrupted or limited preparation phase.",
		flags("reason", s.Reason, "operator_pause", "operator_stop", "shutdown", "restart_recovery",
			"metering_unknown", "playback", "engine_busy", "storage_unavailable", "storage_full", "inventory_error",
			"checkpoint_error", "budget_limit", "mount_changed")...)
	w.Gauge("flodni_subtitle_pass_cursor", "Snapshot entries processed in this phase.", promSample(int64(s.Cursor)))
	var total, checked, ready, outcomes []promtext.Sample
	for _, kind := range []string{"movies", "tv"} {
		k := s.ByKind[kind]
		label := lbl("kind", kind)
		total = append(total, promSample(int64(k.Total), label))
		checked = append(checked, promSample(int64(k.Checked), label))
		ready = append(ready, promSample(int64(k.Ready), label))
		for _, name := range []string{"pending", "cached", "locally_verifiable", "local", "peers",
			"needs_data", "policy", "replaced", "error", "budget_deferred", "attempts_exhausted"} {
			outcomes = append(outcomes, promSample(int64(k.Outcomes[name]), label, lbl("outcome", name)))
		}
	}
	w.Gauge("flodni_subtitle_pass_files", "Distinct file identities in the selected snapshot.", total...)
	w.Gauge("flodni_subtitle_pass_checked", "Snapshot identities checked for readiness since opening the checkpoint.", checked...)
	w.Gauge("flodni_subtitle_pass_ready", "Snapshot identities with a confirmed plan at their latest check in this process.", ready...)
	w.Gauge("flodni_subtitle_pass_results", "Saved preparation outcomes, independent of current plan availability.", outcomes...)
	w.Gauge("flodni_subtitle_pass_network_bytes", "Payload budget, whole-piece grants, shared torrent payload observed and conservative spend for this snapshot.",
		promSample(s.Limit, lbl("account", "limit")), promSample(s.Charged, lbl("account", "reserved")),
		promSample(s.Observed, lbl("account", "observed")), promSample(s.Spent, lbl("account", "spent")))
	w.Gauge("flodni_subtitle_pass_unknown_measurements", "Granted attempts with incomplete traffic measurements in this snapshot.", promSample(s.Unknown))
}
