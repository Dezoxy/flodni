package daemon

import (
	"context"
	"flodni/internal/gostorm/native"
	"flodni/internal/readahead"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func checkPumpGapGauge(t *testing.T, want int) {
	t.Helper()
	const name = "flodni_sessions_with_pump_gap"
	body := scrape(t).Body.String()
	if !strings.Contains(body, "# TYPE "+name+" gauge\n") || strings.Count(body, "\n"+name) != 1 ||
		!strings.Contains(body, fmt.Sprintf("\n%s %d\n", name, want)) {
		t.Fatalf("want one unlabeled %s gauge with value %d", name, want)
	}
}

func TestSessionPumpGapDistance(t *testing.T) {
	newTestApp(t)
	resetSessionState(t)
	withAheadSources(t, aheadPieces(true, false), func(string, int64, int64) int64 { return 0 })
	check := func(want string) {
		t.Helper()
		const name = "flodni_sessions_min_pump_gap_distance_bytes"
		body := scrape(t).Body.String()
		if !strings.Contains(body, "# TYPE "+name+" gauge\n") || strings.Count(body, "\n"+name) != boolToInt(want != "") ||
			want != "" && !strings.Contains(body, "\n"+name+" "+want+"\n") {
			t.Fatalf("want gap distance %q", want)
		}
	}
	open := func(path string, end int64) *TTFFSession {
		s := openAheadSession(path, 500, 1, end, time.Second)
		liveAheadReader(t, s, nil)
		registerPump(t, path, false)
		pumpStateFor(path).pumpOff.Store(100)
		return s
	}
	check("")
	open("/test/first.mkv", 25)
	check("25") // the verified piece ends at file offset 50
	b := open("/test/second.mkv", 40)
	check("10")
	pumpStateFor(b.path).pumpOff.Store(50)
	check("25") // shorter prefix belongs to a reader without a pump gap
	c := open("/test/third.mkv", 50)
	check("0")
	c.confirmed.Store(false)
	check("25")
}

func TestSessionPumpGapGauge(t *testing.T) {
	newTestApp(t)
	resetSessionState(t)
	checkPumpGapGauge(t, 0)
	const path = "/test/gap.mkv"
	s := openAheadSession(path, 500, 1, -1, time.Second)
	liveAheadReader(t, s, nil)
	pm := aheadPieces(true, false, true, false)
	withAheadSources(t, pm, func(string, int64, int64) int64 { return 0 })
	registerPump(t, path, false)
	cursor := &pumpStateFor(path).pumpOff
	cursor.Store(300)
	checkPumpGapGauge(t, 0) // no completed read
	s.recordRead(srcRACacheHit, time.Millisecond, 20, 30)
	s.lastDelivery = deliveredRange{off: 30, end: 50, at: time.Now().UnixNano()}
	// Last read ended at 50. The next byte is missing from both sources.
	cursor.Store(49)
	checkPumpGapGauge(t, 0)
	cursor.Store(50)
	checkPumpGapGauge(t, 0)
	cursor.Store(51)
	checkPumpGapGauge(t, 1)
	s.confirmed.Store(false)
	checkPumpGapGauge(t, 0)
	s.confirmed.Store(true)

	// RAM bridges the missing piece and the engine carries the run to 250.
	sessionCacheRun = func(_ string, off, limit int64) int64 {
		if off == 50 {
			return min(limit, 150) - off
		}
		return 0
	}
	cursor.Store(250)
	checkPumpGapGauge(t, 0)
	cursor.Store(251)
	checkPumpGapGauge(t, 1)
	other := openAheadSession("/test/other.mkv", 500, 1, 160, time.Second)
	liveAheadReader(t, other, nil)
	checkPumpGapGauge(t, 1) // no second pump
	registerPump(t, other.path, false)
	pumpStateFor(other.path).pumpOff.Store(300)
	checkPumpGapGauge(t, 2)
}

func TestSessionPumpGapDuringFill(t *testing.T) {
	newTestApp(t)
	resetSessionState(t)
	s := openAheadSession("/test/filling.mkv", 500, 1, 50, time.Second)
	liveAheadReader(t, s, nil)
	registerPump(t, s.path, false)
	cursor := &pumpStateFor(s.path).pumpOff
	cursor.Store(50)
	withAheadSources(t, aheadPieces(true, false, false), func(_ string, off, limit int64) int64 {
		// The pump fills the next piece just after the cache observes an empty frontier.
		run := min(cursor.Load(), limit) - off
		cursor.Store(150)
		return run
	})
	checkPumpGapGauge(t, 0)
	if cursor.Load() != 150 {
		t.Fatal("pump did not advance during the scrape")
	}
	checkPumpGapGauge(t, 0) // The next scrape sees the new coverage and cursor together.
}

func TestSessionPumpGapBounds(t *testing.T) {
	const capEnd = 100 + aheadScanCap
	for _, tc := range []struct {
		name           string
		end, size, run int64
		pieces         *native.FilePieceMap
		want           int
	}{
		{"absent engine", 100, 500, 0, nil, 0},
		{"invalid piece length", 100, 500, 0, &native.FilePieceMap{}, 0},
		{"truncated bitmap", 100, 500, 50, aheadPieces(true, true), 0},
		{"at EOF", 500, 500, 0, aheadPieces(false), 0},
		{"run to EOF", 100, 500, 400, aheadPieces(true, true), 0},
		{"cap", 100, capEnd + 10, aheadScanCap, &native.FilePieceMap{PieceLen: 2 * gb, Complete: []bool{false}}, 0},
		{"inside cap", 100, capEnd + 10, aheadScanCap - 1, &native.FilePieceMap{PieceLen: 2 * gb, Complete: []bool{false}}, 1},
		{"complete last piece", math.MaxInt64 - 1, math.MaxInt64, 0, &native.FilePieceMap{PieceLen: math.MaxInt64 - 2, First: 1, Complete: []bool{true}}, 0},
		{"last byte", math.MaxInt64 - 1, math.MaxInt64, 0, &native.FilePieceMap{PieceLen: math.MaxInt64, Complete: []bool{false}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newTestApp(t)
			resetSessionState(t)
			s := openAheadSession("/test/bounds.mkv", tc.size, 1, tc.end, time.Minute)
			liveAheadReader(t, s, nil)
			registerPump(t, s.path, false)
			pumpStateFor(s.path).pumpOff.Store(math.MaxInt64)
			withAheadSources(t, tc.pieces, func(_ string, off, limit int64) int64 {
				if off == tc.end {
					return min(limit-off, tc.run)
				}
				return 0
			})
			checkPumpGapGauge(t, tc.want)
		})
	}
}

func TestSessionPumpGapScanGuard(t *testing.T) {
	newTestApp(t)
	resetSessionState(t)
	s := openAheadSession("/test/guard.mkv", mb, 1, 10, time.Minute)
	liveAheadReader(t, s, nil)
	registerPump(t, s.path, false)
	pumpStateFor(s.path).pumpOff.Store(mb)
	// The bounded walk keeps advancing. Reaching the guard leaves coverage unknown.
	withAheadSources(t, &native.FilePieceMap{PieceLen: mb, Complete: []bool{false}}, func(string, int64, int64) int64 { return 1 })
	checkPumpGapGauge(t, 0)
}

// Both streams have 24 MiB buffered when the shorter pump reaches EOF.
// Its player can still be reading the tail as the longer pump advances.
func TestSessionPumpGapAtEOFHandoff(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep_primary_%t", keep), func(t *testing.T) {
			useEngineReadPath(t) // 64 MiB total, 4 MiB chunks
			resetSessionState(t)
			cfg := *gc()
			cfg.FillPaceEnabled = false
			globalConfig.Store(&cfg)
			const start, chunk = 80 * mb, 4 * mb
			a := engineHandle("/test/long.mkv", gb)
			b, _ := pumpHandle("/test/short.mkv", start+24*mb)
			registerHandle(t, a, b)
			for _, h := range []*MkvHandle{a, b} {
				h.lastOff = start
				h.isPrimaryHandle.Store(true)
				registerPump(t, h.path, true)
			}
			read := func(_ int, p []byte, _ int64) (int, error) { return len(p), nil }
			rd := &fakeReader{readFn: read}
			ps := pumpStateFor(a.path)
			ps.pumpOff.Store(start)
			fill := func() {
				t.Helper()
				for off := ps.pumpOff.Load(); off-start < cfg.ReadAheadBudget; {
					stop, next := a.nativePumpChunk(rd, off, chunk, start)
					if stop {
						t.Fatal("long pump stopped")
					}
					if next == off {
						return
					}
					ps.pumpOff.Store(next)
					off = next
				}
				t.Fatal("long pump exceeded the lead limit")
			}
			fill()
			if ps.pumpOff.Load() != start+24*mb || raCache.CoveredRun(a.path, start, a.size) != 24*mb {
				t.Fatal("long pump did not fill its initial share")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			takeSlot(b)
			b.nativePump(ctx, &fakeReader{readFn: read}, start, pumpStateFor(b.path))
			if currentPumpBudget("").playing != 1 || raCache.CoveredRun(b.path, start, b.size) != 24*mb {
				t.Fatal("short pump did not finish its tail")
			}
			b.isPrimaryHandle.Store(keep)
			fill()
			s := openAheadSession(a.path, a.size, 1, -1, time.Second)
			a.lastOff = start + 16*mb
			s.recordRead(srcRACacheHit, time.Millisecond, 128<<10, a.lastOff-(128<<10))
			liveAheadReader(t, s, a)
			withAheadSources(t, &native.FilePieceMap{PieceLen: chunk, Complete: make([]bool, a.size/chunk)}, sessionCacheRun)
			end := ps.pumpOff.Load()
			run := raCache.CoveredRun(a.path, start, end)
			wantLead, wantReserved := 56*mb, int64(0)
			if keep {
				wantLead, wantReserved = 32*mb, 24*mb
			}
			if reserved := currentPumpBudget("").reserved; reserved != wantReserved {
				t.Fatalf("reserved=%d want %d", reserved, wantReserved)
			}
			if end-start != wantLead || run != wantLead {
				t.Fatalf("lead=%d contiguous=%d want %d", end-start, run, wantLead)
			}
			// Without a primary, the short file yields four chunks to fit
			// the long pump's 56 MiB lead. A live tail keeps all six.
			wantAhead := int64(4)
			if keep {
				wantAhead = 0
			}
			if raCache.NearPlayerEvictions() != 0 || raCache.EvictionsByReason()[readahead.ReasonAhead] != wantAhead {
				t.Fatalf("near=%d evictions=%v want ahead=%d", raCache.NearPlayerEvictions(), raCache.EvictionsByReason(), wantAhead)
			}
			if got := raCache.CoveredRun(b.path, start+wantAhead*chunk, b.size); got != b.size-start-wantAhead*chunk {
				t.Fatalf("short file retained %d contiguous bytes after %d evictions", got, wantAhead)
			}
			checkPumpGapGauge(t, 0)
			if keep {
				// The longer pump has already passed this chunk. A real hole in
				// its otherwise contiguous lead must still be visible at scrape.
				raCache.Drop(a.path, start+20*mb, start+24*mb)
				checkPumpGapGauge(t, 1)
			}
		})
	}
}
