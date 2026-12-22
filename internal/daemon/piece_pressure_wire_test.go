package daemon

import (
	"fmt"
	"strings"
	"testing"
)

func TestPiecePressureMetricsAndWarmer(t *testing.T) {
	deps := addWarmerDeps(nil, nil)
	check := func(budget, active, trimmed int64) {
		t.Helper()
		if deps.MemoryPressure == nil || deps.MemoryPressure() != (active != 0) {
			t.Fatal("warmer missed current piece pressure")
		}
		body := scrape(t).Body.String()
		for _, m := range []struct {
			name, kind string
			value      int64
		}{
			{"flodni_piece_cache_budget_bytes", "gauge", budget},
			{"flodni_piece_cache_pressure", "gauge", active},
			{"flodni_piece_cache_trimmed_bytes_total", "counter", trimmed},
		} {
			if !strings.Contains(body, "# TYPE "+m.name+" "+m.kind+"\n") ||
				!strings.Contains(body, fmt.Sprintf("\n%s %d\n", m.name, m.value)) ||
				strings.Contains(body, "\n"+m.name+"{") {
				t.Errorf("missing or labelled %s = %d", m.name, m.value)
			}
		}
	}
	startPiecePressure(0, nil)
	check(0, 0, 0)
	defer piecePressure.budget.Store(0)
	defer piecePressure.trimmed.Store(0)
	defer piecePressure.active.Store(false)
	piecePressure.budget.Store(100)
	piecePressure.trimmed.Store(20)
	piecePressure.active.Store(true)
	check(100, 1, 20)
	piecePressure.active.Store(false)
	check(100, 0, 20)
}

func TestPiecePressureSkipsPredictionsUntilRelief(t *testing.T) {
	fe, h, _ := gapPump(t)
	const chunk = 4 * mb
	const next = gapStart + chunk
	held := len(masterDataSemaphore)
	piecePressure.active.Store(true)
	defer piecePressure.active.Store(false)
	for _, miss := range []bool{false, true} {
		h.predictChunk(next, chunk, miss)
		if !flightFree(h.path, next)() || len(masterDataSemaphore) != held {
			t.Fatal("prediction reserved resources under pressure")
		}
	}
	engineQuiet(t, fe)
	piecePressure.active.Store(false)
	h.predictChunk(next, chunk, false)
	waitUntil(t, "resumed prediction", flightFree(h.path, next))
	if len(fe.blockCalls()) != 1 || !raCache.Covered(h.path, next, next+chunk-1) {
		t.Fatal("prediction did not resume after relief")
	}
}

func TestPiecePressureAfterPredictionAdmission(t *testing.T) {
	fe, h, _ := gapPump(t)
	const chunk = 4 * mb
	const next = gapStart + chunk
	held := len(masterDataSemaphore)
	r, ok := h.reserveChunk(next, chunk, false)
	if !ok || !trySpeculativeSlot() {
		t.Fatal("missing prediction reservation")
	}
	piecePressure.active.Store(true)
	defer piecePressure.active.Store(false)
	r.runPrediction(chunk)
	engineQuiet(t, fe)
	if !flightFree(h.path, next)() || len(masterDataSemaphore) != held {
		t.Fatal("skipped worker leaked a prediction or data slot")
	}
}

func TestPiecePressurePreservesPlaybackGap(t *testing.T) {
	fe, h, ps := gapPump(t)
	piecePressure.active.Store(true)
	defer piecePressure.active.Store(false)
	const chunk = 4 * mb
	var gap pumpGap
	if !gap.repair(t.Context(), h, ps, gapStart+32*mb, chunk, h.lastOff, gapShare(h, chunk)) ||
		len(fe.blockCalls()) != 1 || !raCache.Covered(h.path, gapStart, gapStart+chunk-1) {
		t.Fatal("memory pressure blocked playback repair")
	}
}

func TestPiecePressurePreservesFirstRead(t *testing.T) {
	fe := useEngineReadPath(t)
	h := engineHandle("/test/player.mkv", gb)
	piecePressure.active.Store(true)
	defer piecePressure.active.Store(false)
	if got := readBytes(t, h, 4096, 0); len(got) != 4096 || len(fe.aheadCalls()) == 0 {
		t.Fatal("memory pressure blocked foreground demand")
	}
}

func TestPiecePressurePreservesSeekAndResumeLanding(t *testing.T) {
	piecePressure.active.Store(true)
	defer piecePressure.active.Store(false)
	t.Run("seek", checkSeekLanding)
	t.Run("resume", checkResumeLanding)
}
