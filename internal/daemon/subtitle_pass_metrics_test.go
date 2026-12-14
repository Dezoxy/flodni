package daemon

import (
	"os"
	"strings"
	"testing"

	"flodni/internal/config"
	"flodni/internal/promtext"
)

func TestSubtitlePassReportsBoundedMetrics(t *testing.T) {
	const private = "private-file-or-run"
	s := subtitlePassStatus{
		ID: private, State: "paused", Reason: "playback", Phase: "bounded-fetch", Cursor: 4,
		Limit: 700, Charged: 200, Observed: 210, Spent: 250, Unknown: 1,
		auditLosses: 6,
		Sweep:       1, Scheduling: subtitlePassSchedulingStatus{
			Waiting: "playback", Waits: map[string]int64{"import": 5, private: 12345},
			WaitMS:      map[string]int64{"live_limit": 2350, private: 12345},
			Activations: 4, Existing: 3, Timeouts: 2, SourceDeferred: 1,
		},
		ByKind: map[string]subtitlePassKindStatus{
			"movies": {Total: 7, Checked: 4, Ready: 3, Outcomes: map[string]int{"local": 2, private: 9}},
			"tv":     {Total: 2, Outcomes: map[string]int{"cached": 1}},
			private:  {Total: 12345},
		},
	}
	var w promtext.Writer
	writeSubtitlePassMetrics(&w, s)
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	out := string(w.Bytes())
	for _, line := range []string{
		`state{state="paused"} 1`, `state{state="running"} 0`, `phase{phase="bounded-fetch"} 1`,
		`reason{reason="playback"} 1`, `reason{reason="engine_busy"} 0`, "cursor 4", `files{kind="movies"} 7`,
		`checked{kind="movies"} 4`, `ready{kind="movies"} 3`, `ready{kind="tv"} 0`,
		`results{kind="tv",outcome="cached"} 1`, `results{kind="movies",outcome="local"} 2`,
		`network_bytes{account="reserved"} 200`, `network_bytes{account="observed"} 210`,
		`network_bytes{account="spent"} 250`, "unknown_measurements 1",
		"sweep 1", `waiting{reason="playback"} 1`, `waits_total{reason="import"} 5`,
		`wait_seconds_total{reason="live_limit"} 2.35`, "activations_total 4", "existing_total 3",
		"timeouts_total 2", "source_deferrals_total 1", "audit_losses_total 6",
	} {
		if !strings.Contains(out, "flodni_subtitle_pass_"+line+"\n") {
			t.Errorf("missing sample: %s", line)
		}
	}
	if strings.Contains(out, private) || strings.Contains(out, "12345") {
		t.Fatal("unbounded values reached the metrics")
	}
}

func TestSubtitlePassStartupIsPassive(t *testing.T) {
	useTestGlobals(t)
	a := newTestApp(t)
	cfg := &config.Config{}
	dir := t.TempDir()
	source := t.TempDir()
	mount := newSubtitleMount(true, nil)
	t.Cleanup(func() { stopSubtitleMount(mount) })
	a.subtitlePlanMount.Store(mount)
	mount.disk = newSubtitlePlanDisk(mount.ctx, t.TempDir())
	if mount.disk == nil {
		t.Fatal("test plan store unavailable")
	}
	a.openSubtitlePass(cfg, mount, source, dir)
	cfg.SubtitlePlanMaintenance = true
	a.openSubtitlePass(cfg, nil, source, dir)
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 || a.subtitlePass.Load() != nil {
		t.Fatalf("disabled maintenance or missing mount touched state: %d files, %v", len(files), err)
	}
	for range 2 {
		a.openSubtitlePass(cfg, mount, source, dir)
		pass := a.subtitlePass.Load()
		if pass == nil {
			t.Fatal("maintenance did not open")
		}
		if got := pass.status(); got.State != "idle" || got.Total != 0 || got.Charged != 0 {
			t.Fatalf("maintenance launch started work: %+v", got)
		}
		a.closeSubtitlePass()
		a.closeSubtitlePass()
		if a.subtitlePass.Load() != nil {
			t.Fatal("maintenance owner remained after shutdown")
		}
	}
}
