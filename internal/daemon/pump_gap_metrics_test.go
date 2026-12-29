package daemon

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"flodni/internal/gostorm/native"
)

func TestPumpGapMetricSeries(t *testing.T) {
	body := scrape(t).Body.String()
	names := []string{
		"attempts_total", "publications_total", "unpublished_total", "prefix_bytes_total",
		`coverage_total{result="advanced"}`, `coverage_total{result="no_gain"}`, `coverage_total{result="unknown"}`,
		`deferrals_total{reason="pressure"}`, `deferrals_total{reason="demand"}`, `deferrals_total{reason="slots"}`,
	}
	for _, name := range names {
		if !strings.Contains(body, "\nflodni_pump_repair_"+name+" ") {
			t.Errorf("missing repair series %s", name)
		}
	}
	if got := strings.Count(body, "\nflodni_pump_repair_"); got != len(names) {
		t.Fatalf("got %d repair series, want %d", got, len(names))
	}
}

func TestPumpGapMetricCoverage(t *testing.T) {
	for _, outcome := range []string{"advanced", "no_gain", "unknown", "unpublished"} {
		t.Run(outcome, func(t *testing.T) {
			fe, h, ps := gapPump(t)
			verifiedGapPrefix(3)
			fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
				switch outcome {
				case "no_gain":
					verifiedGapPrefix(1) // lost earlier verified pieces
				case "unknown":
					pumpGapFilePieces = func(string, int, int64, int64, int) *native.FilePieceMap { return nil }
				case "unpublished":
					return 0, context.DeadlineExceeded
				}
				fillPattern(p, off)
				return len(p), nil
			}
			before := repairStats.prefixBytes.Load()
			counts := map[string]*atomic.Int64{
				"attempts": &pumpRepairAttempts, "publications": &pumpRepairPublications,
				"advanced": &repairStats.advanced, "no_gain": &repairStats.noGain,
				"unknown": &repairStats.unknown, "unpublished": &repairStats.unpublished,
			}
			want := make(map[string]int64)
			for k, c := range counts {
				want[k] = c.Load()
			}
			want[outcome]++
			want["attempts"]++
			if outcome != "unpublished" {
				want["publications"]++
			}
			var g pumpGap
			if !g.repair(t.Context(), h, ps, gapStart+56*mb, 4*mb, h.lastOff, 64*mb) {
				t.Fatal("repair not admitted")
			}
			for k, c := range counts {
				if got := c.Load(); got != want[k] {
					t.Errorf("%s=%d, want %d", k, got, want[k])
				}
			}
			if got := repairStats.prefixBytes.Load() - before; got != 4*mb*int64(boolToInt(outcome == "advanced")) {
				t.Errorf("prefix change = %d", got)
			}
		})
	}
}

func TestPumpGapReplacementDuringMeasurement(t *testing.T) {
	for _, name := range []string{"empty", "refilled"} {
		t.Run(name, func(t *testing.T) {
			fe, h, ps := gapPump(t)
			h.ram = raCache.OpenSource(h.path, h.hash, h.fileID, h.size)
			defer h.ram.Release()
			if !h.ram.Bind(h.hash, h.fileID, h.size) {
				t.Fatal("could not bind original source")
			}
			verifiedGapPrefix(3)
			fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
				// Replace the file after the old repair lands, during the
				// new piece snapshot and before the next RAM observation.
				pumpGapFilePieces = func(hash string, id int, from, limit int64, _ int) *native.FilePieceMap {
					ramHandle(t, h.path, ramOther)
					if name == "refilled" {
						raCache.Put(h.path, off, off+4*mb-1, make([]byte, 4*mb))
					}
					return sessionFilePieces(hash, id, from, limit)
				}
				fillPattern(p, off)
				return len(p), nil
			}
			unknown, bytes := repairStats.unknown.Load(), repairStats.prefixBytes.Load()
			advanced, flat := repairStats.advanced.Load(), repairStats.noGain.Load()
			var g pumpGap
			if !g.repair(t.Context(), h, ps, gapStart+56*mb, 4*mb, h.lastOff, 64*mb) || !h.ram.Stale() {
				t.Fatal("did not replace the source during measurement")
			}
			if repairStats.unknown.Load() != unknown+1 || repairStats.prefixBytes.Load() != bytes ||
				repairStats.advanced.Load() != advanced || repairStats.noGain.Load() != flat || g.followup != nil {
				t.Fatal("credited coverage or scheduled a follow-up across a replacement")
			}
		})
	}
}
