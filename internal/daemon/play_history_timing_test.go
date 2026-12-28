package daemon

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"flodni/internal/atomicfile"
)

func timingNow() time.Time { return time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC) }

func timingIncident(at int64) playHistoryEvent {
	return playHistoryEvent{outcome: "interrupted", failures: 1,
		timing: &playFailureTiming{FirstMS: at, LastMS: at, Phase: "early"}}
}

func TestPlaybackTimingCheckpoint(t *testing.T) {
	dir := t.TempDir()
	h := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
	for i := range 33 {
		h.record(timingIncident(int64(i)))
	}
	h.record(playHistoryEvent{outcome: "served", eligible: true, stalls: 1})
	h.close()
	primary, err := os.ReadFile(filepath.Join(dir, playHistoryName))
	if err != nil || bytes.Contains(primary, []byte("early")) {
		t.Fatalf("primary changed: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, playTimingName))
	if err != nil || info.Mode() != 0600 || info.Size() > playTimingSize {
		t.Fatalf("unsafe checkpoint: %v", err)
	}
	restart := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
	restart.close()
	got := restart.snapshot().timing
	if got == nil || len(got.Incidents) != 32 || got.Incidents[0] == nil ||
		*got.Incidents[0] != [4]any{int64(2), int64(2), "early", nil} || got.Incidents[31] != nil {
		t.Fatalf("duplicate rows, eviction or missing timing misaligned: %+v", got)
	}
}

func TestPlaybackTimingUnsafeOrMismatched(t *testing.T) {
	for _, name := range []string{"old", "crash", "symlink", "hardlink", "loose", "excess", "future", "invalid", "extra", "unknown", "null", "unmatched", "external"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, playTimingName)
			save := func(raw []byte) {
				t.Helper()
				if err := atomicfile.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			h := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
			event := timingIncident(5)
			if name == "old" {
				event.timing = nil
			}
			h.record(event)
			h.close()
			raw, err := os.ReadFile(path)
			if name != "old" && err != nil {
				t.Fatal(err)
			}
			switch name {
			case "old":
				if !os.IsNotExist(err) {
					t.Fatal("unnecessary companion")
				}
			case "crash":
				// Primary advances without changing a single incident.
				h = startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
				h.record(playHistoryEvent{outcome: "short"})
				h.close()
				save(raw)
			case "symlink", "hardlink":
				target := path + ".other"
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				link := os.Symlink
				if name == "hardlink" {
					link = os.Link
				}
				if err := link(target, path); err != nil {
					t.Fatal(err)
				}
			case "loose":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "excess":
				save(make([]byte, playTimingSize+1))
			case "future":
				save(bytes.Replace(raw, []byte(`"schema":1`), []byte(`"schema":2`), 1))
			case "invalid", "extra", "unknown", "null", "unmatched":
				var checkpoint playTimingCheckpoint
				if err := json.Unmarshal(raw, &checkpoint); err != nil {
					t.Fatal(err)
				}
				row := checkpoint.Incidents[0]
				switch name {
				case "invalid":
					row.LastMS++
				case "extra":
					checkpoint.Incidents = append(checkpoint.Incidents, nil)
				case "unknown":
					row.Phase = "unrecognized"
				case "null":
					checkpoint.Incidents = nil
				case "unmatched":
					row.RecoveryMS = new(int64)
				}
				bad, err := json.Marshal(checkpoint)
				if err != nil {
					t.Fatal(err)
				}
				save(bad)
			case "external":
				save(append(raw, ' '))
			}
			before, _ := os.ReadFile(path)
			restart := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
			s := restart.snapshot()
			restart.record(timingIncident(10))
			restart.close()
			if s.Degraded || len(s.Incidents) != 1 || s.timing != nil {
				t.Fatalf("unmatched evidence: %+v", s)
			}
			if after, _ := os.ReadFile(path); name != "old" && name != "crash" && !bytes.Equal(before, after) {
				t.Fatal("unrecognized state overwritten")
			}
			again := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
			again.close()
			if got := again.snapshot(); got.Degraded || len(got.Incidents) != 2 {
				t.Fatal("primary stalled")
			} else if name == "old" || name == "crash" {
				if got.timing == nil || got.timing.Incidents[0] != nil || got.timing.Incidents[1] == nil {
					t.Fatal("fresh evidence not saved separately from stale history")
				}
			}
		})
	}
}

func TestPlaybackTimingBlockedWriter(t *testing.T) {
	dir := t.TempDir()
	blocked, release, primary := make(chan struct{}), make(chan struct{}), make(chan struct{}, 2)
	h := startPlaybackHistory(dir, "dev", timingNow, func(root *os.Root, name string, raw []byte, mode os.FileMode) error {
		if name == playTimingName {
			close(blocked)
			<-release
			return os.ErrPermission
		}
		err := atomicfile.WriteFileAt(root, name, raw, mode)
		primary <- struct{}{}
		return err
	})
	defer h.close()
	defer close(release)
	wait := func(c chan struct{}) {
		t.Helper()
		select {
		case <-c:
		case <-time.After(3 * time.Second):
			t.Fatal("writer stalled")
		}
	}
	h.record(timingIncident(1))
	wait(primary)
	wait(blocked)
	h.record(timingIncident(2))
	wait(primary)
	raw, err := os.ReadFile(filepath.Join(dir, playHistoryName))
	state, ok := decodePlayHistory(raw, timingNow())
	if err != nil || !ok || len(state.Incidents) != 2 {
		t.Fatal("primary update lost")
	}
}

func maxPlaybackTiming(t *testing.T) *dashboardFailureTiming {
	t.Helper()
	maxMS := int64(playHistoryTimeLimit)
	rows := make([]playHistoryIncident, playHistoryIncidentLimit)
	for n := range rows {
		rows[n] = playHistoryIncident{Outcome: "served", Failures: 1, timing: &playFailureTiming{maxMS, maxMS, "after_seek", &maxMS}}
	}
	return dashboardTiming(rows)
}

func TestPlaybackTimingBudget(t *testing.T) {
	s := maxPlaybackTiming(t)
	raw, err := json.Marshal(s)
	size := len(raw) + len(`,"playback_failure_timing":`)
	if err != nil || s == nil || len(s.Incidents) != 32 || size > 2560 {
		t.Fatalf("invalid timing body budget %d bytes: %v", size, err)
	}
	t.Logf("failure timing including field name %d bytes", size)
}

func TestPlaybackTimingUnknown(t *testing.T) {
	h := &playbackHistory{now: timingNow, release: "dev"}
	at := timingNow()
	h.state.add(at, "dev", timingIncident(20))
	h.state.add(at.Add(time.Minute), "dev", timingIncident(21))
	if got := h.snapshot(); len(got.Incidents) != 0 || got.timing != nil {
		t.Fatal("clock rollback leaked filtered records")
	}
	h.state.prune(at.AddDate(0, 0, 30))
	if len(h.state.Incidents) != 0 || h.snapshot().timing != nil {
		t.Fatal("expired rows retained")
	}
}

func TestPlaybackTimingExternalEdit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, playTimingName)
	h := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
	h.record(timingIncident(5))
	h.close()
	restart := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
	defer restart.close()
	// Another writer published different but well-formed bytes after startup.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var checkpoint playTimingCheckpoint
	if err := json.Unmarshal(raw, &checkpoint); err != nil {
		t.Fatal(err)
	}
	checkpoint.Incidents[0].FirstMS, checkpoint.Incidents[0].LastMS = 3, 3
	edited, err := json.Marshal(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.WriteFile(path, edited, 0600); err != nil {
		t.Fatal(err)
	}
	restart.record(timingIncident(6))
	restart.close()
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, edited) {
		t.Fatal("external edit overwritten")
	}
	again := startPlaybackHistory(dir, "dev", timingNow, atomicfile.WriteFileAt)
	again.close()
	if got := again.snapshot(); got.timing != nil || len(got.Incidents) != 2 || got.Degraded {
		t.Fatal("external timing contaminated new history")
	}
}

func TestPlaybackTimingValidation(t *testing.T) {
	negative, excess := int64(-1), int64(playHistoryTimeLimit+1)
	for _, bad := range []playFailureTiming{
		{-1, 0, "early", nil}, {2, 1, "early", nil}, {0, excess, "early", nil},
		{0, 0, "early", &negative}, {0, 0, "early", &excess}, {0, 0, "playback", nil},
		{15001, 15001, "early", nil}, {0, 0, "foreign", nil},
	} {
		if bad.valid() {
			t.Errorf("accepted %+v", bad)
		}
	}
	var state playHistoryState
	state.add(timingNow(), "dev", timingIncident(5))
	state.add(timingNow(), "dev", playHistoryEvent{outcome: "served", eligible: true, stalls: 1})
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	timing := timingIncident(1).timing
	companion, err := json.Marshal(playTimingCheckpoint{1, historyDigest(raw), []*playFailureTiming{timing, timing}})
	if err != nil {
		t.Fatal(err)
	}
	state.Incidents[0].timing = nil
	if restoreTiming(companion, raw, &state) || state.Incidents[0].timing != nil {
		t.Fatal("partially attached when a later row had no failures")
	}
}

func TestPlaybackTimingUnknownPhaseFloor(t *testing.T) {
	for _, ms := range []int64{1, 14999, 15000} {
		var state playHistoryState
		state.add(timingNow(), "dev", playHistoryEvent{outcome: "interrupted", failures: 1})
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		row := &playFailureTiming{FirstMS: ms, LastMS: ms, Phase: "unknown"}
		companion, err := json.Marshal(playTimingCheckpoint{1, historyDigest(raw), []*playFailureTiming{row}})
		if err != nil {
			t.Fatal(err)
		}
		want := ms >= 15000
		if restoreTiming(companion, raw, &state) != want || (state.Incidents[0].timing != nil) != want {
			t.Errorf("unknown phase at %d ms: want restore=%t", ms, want)
		}
	}
}
