package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/gostorm/torr"
	"flodni/internal/warmer"
	"flodni/internal/warmup"

	"github.com/anacrolix/torrent/metainfo"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func dashboardEvidence(t *testing.T, name string) map[string]int64 {
	t.Helper()
	scopes, err := apiauth.ParseScopes("read")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/dashboard/v1", nil)
	req = req.WithContext(apiauth.WithIdentity(req.Context(), apiauth.Identity{Scopes: scopes}))
	rec := httptest.NewRecorder()
	handleDashboard(rec, req)
	var got map[string]json.RawMessage
	var counts map[string]int64
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || json.Unmarshal(got[name], &counts) != nil || counts == nil {
		t.Fatalf("missing or invalid %s", name)
	}
	return counts
}

func TestDashboardIntegrityReadOverlap(t *testing.T) {
	setupDashboardPlayback(t)
	const path = "/private/fixture.mkv"
	t.Cleanup(func() { forgetPathFiles(path) })
	stubSpans(t, func(string, int64, int64) []torr.FileSpan {
		return []torr.FileSpan{{FileID: 1, Lo: 10, Hi: 20, Size: 50}}
	})
	timers := stubDropTimer(t)
	hash := metainfo.NewHashFromHex(dashboardTestHash)
	pump := &fakeReader{}
	app.activePumps.Store(path, &NativePumpState{reader: pump})
	defer app.activePumps.Delete(path)
	old := readInnerCall
	defer func() { readInnerCall = old }()
	readInnerCall = func(_ *MkvHandle, _ context.Context, dest []byte, _ int64) (fuse.ReadResult, syscall.Errno) {
		onPieceHashFailed(hash, 10, 10)
		timers.fire()
		return fuse.ReadResultData(dest), 0
	}
	for _, tc := range []struct {
		off    int64
		fileID int
		hash   string
		want   int64
	}{
		{5, 1, dashboardTestHash, 0}, {6, 1, dashboardTestHash, 1}, {19, 1, dashboardTestHash, 1}, {20, 1, dashboardTestHash, 0},
		{10, 2, dashboardTestHash, 0}, {10, 1, strings.Repeat("a", 40), 0}, {10, 0, dashboardTestHash, 0},
	} {
		h := readHandle(path, 50)
		if tc.fileID != 0 {
			h.holdFile(tc.hash, tc.fileID)
		}
		before := dashboardEvidence(t, "integrity")
		result, errno := h.Read(t.Context(), make([]byte, 5), tc.off)
		h.dropFile()
		if errno != 0 {
			t.Fatal(errno)
		}
		result.Done()
		got := dashboardEvidence(t, "integrity")
		if len(got) != 10 || got["fuse_read_overlaps"]-before["fuse_read_overlaps"] != tc.want ||
			got["pump_invalidations"]-before["pump_invalidations"] != 1 || got["file_spans"]-before["file_spans"] != 1 {
			t.Fatalf("offset %d file %d: before=%v after=%v", tc.off, tc.fileID, before, got)
		}
	}
	body := scrape(t).Body.String()
	sample := dashboardEvidence(t, "integrity")
	for _, key := range []string{"fuse_read_overlaps", "incomplete_scans", "pump_invalidations", "ram_chunks_dropped"} {
		if !strings.Contains(body, fmt.Sprintf("\nflodni_piece_%s_total %d\n", key, sample[key])) {
			t.Errorf("missing or inconsistent metric for %s", key)
		}
	}
	if _, ok := getDashboard(t)["integrity"]; ok {
		t.Fatal("reader evidence disclosed without read scope")
	}
}

func TestDashboardIntegrityConcurrentReads(t *testing.T) {
	setupDashboardPlayback(t)
	h := readHandle("/private/concurrent.mkv", 50)
	defer forgetPathFiles(h.path)
	defer h.dropFile()
	app.activeHandles.Store(h, true)
	defer app.activeHandles.Delete(h)
	stubSpans(t, func(string, int64, int64) []torr.FileSpan {
		return []torr.FileSpan{{FileID: 1, Lo: 10, Hi: 20, Size: 50}}
	})
	timers := stubDropTimer(t)
	hash := metainfo.NewHashFromHex(dashboardTestHash)
	check := func(t *testing.T, want int64) {
		t.Helper()
		before := pieceReadOverlaps.Load()
		onPieceHashFailed(hash, 10, 10)
		timers.fire()
		if got := pieceReadOverlaps.Load() - before; got != want {
			t.Fatalf("observed %d overlapping requests, want %d", got, want)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		old := readInnerCall
		defer func() { readInnerCall = old }()
		readInnerCall = func(_ *MkvHandle, ctx context.Context, _ []byte, _ int64) (fuse.ReadResult, syscall.Errno) {
			<-ctx.Done()
			return nil, syscall.EINTR
		}
		start := func(off int64) func() {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			done := make(chan syscall.Errno, 1)
			go func() {
				_, errno := h.Read(ctx, make([]byte, 5), off)
				done <- errno
			}()
			synctest.Wait()
			return func() {
				cancel()
				if errno := <-done; errno != syscall.EINTR {
					t.Fatalf("read returned %v", errno)
				}
			}
		}
		first, second := start(10), start(13)
		check(t, 0) // Both requests predate file resolution.
		h.holdFile(dashboardTestHash, 1)
		check(t, 2)
		first()
		check(t, 1)
		if errno := h.Release(t.Context()); errno != 0 {
			t.Fatal(errno)
		}
		if timer, ok := app.priorityTimers.LoadAndDelete(h.path); ok {
			timer.(*time.Timer).Stop()
		}
		h.holdFile(dashboardTestHash, 1) // A late resolver cannot revive a released handle.
		check(t, 0)
		second()
	})
}

func TestDashboardIntegrityScanBound(t *testing.T) {
	setupDashboardPlayback(t)
	stubSpans(t, func(string, int64, int64) []torr.FileSpan {
		return []torr.FileSpan{{FileID: 1, Lo: 10, Hi: 20, Size: 50}}
	})
	stubDropTimer(t)
	hash := metainfo.NewHashFromHex(dashboardTestHash)
	before := dashboardEvidence(t, "integrity")
	h := readHandle("/private/overflow.mkv", 50)
	h.holdFile(dashboardTestHash, 1)
	defer h.dropFile()
	defer forgetPathFiles(h.path)
	// Every request matches, so any partial count is visible regardless of scan order.
	for i := 1; i <= 129; i++ {
		r := &torrentRead{started: time.Now(), off: 10, end: 15}
		fuseReadsInFlight.Store(r, h)
		defer fuseReadsInFlight.Delete(r)
		if i >= 128 {
			onPieceHashFailed(hash, 10, 10)
		}
	}
	got := dashboardEvidence(t, "integrity")
	if got["fuse_read_overlaps"]-before["fuse_read_overlaps"] != 128 ||
		got["incomplete_scans"]-before["incomplete_scans"] != 1 || got["file_spans"]-before["file_spans"] != 2 {
		t.Fatalf("bounded census changed cleanup: before %v, after %v", before, got)
	}
}

func TestDashboardWarmupOutcomes(t *testing.T) {
	setupDashboardStorage(t)
	warmup.DiskWarmup = &warmup.DiskWarmupCache{}
	stop := make(chan struct{})
	prev := addWarmer
	defer func() { close(stop); addWarmer = prev }()
	addWarmer = warmer.New(warmer.Deps{
		Stop: stop, Workers: 1, EvictWait: time.Millisecond, RetryDelays: []time.Duration{time.Millisecond},
		Enabled: func() bool { return true }, PlaybackOpen: func() bool { return false },
		Live: func(string) bool { return true }, Policy: func() warmup.EvictPolicy { return warmup.EvictNone },
		Fill: func(req warmup.FillRequest) (warmup.FillResult, error) {
			errs := []error{nil, warmup.ErrTimeout, warmup.ErrEvicted, errors.New("private reason"), warmer.ErrIndexMismatch, warmup.ErrNoRoom}
			return warmup.FillResult{}, errs[req.Key.FileIdx]
		},
		Record: func(warmer.Update) {}, DeliveredAt: func(warmup.FileKey, int64) time.Time { return time.Time{} },
	})
	for i := 1; i <= 5; i++ {
		addWarmer.Add("aa", []warmer.File{{Index: i, Size: 100}})
	}
	waitUntil(t, "two retries", func() bool {
		st := addWarmer.Stats()
		return st.Fills[warmer.OutcomeLost] == 2 && st.Fills[warmer.OutcomeWriteFailed] == 2 && st.Fills[warmer.OutcomeNoRoom] == 1 && st.RetriesExhausted == 2
	})
	got := dashboardEvidence(t, "warmup_outcomes")
	want := map[string]int64{
		"timeouts": 1, "wake_errors": 0, "lost": 2, "write_failed": 2, "index_mismatch": 1,
		"no_room": 1, "dropped_queue_full": 0, "retries_scheduled": 2, "retries_started": 2, "retries_exhausted": 2,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("warmup=%v want %v", got, want)
	}
	if _, ok := getDashboard(t)["warmup_outcomes"]; ok {
		t.Fatal("warmup evidence disclosed without read scope")
	}
	body := scrape(t).Body.String()
	for _, stage := range []string{"scheduled", "started", "exhausted"} {
		if !strings.Contains(body, `flodni_warm_retries_total{stage="`+stage+`"} 2`+"\n") {
			t.Errorf("missing retry metric %s", stage)
		}
	}
}
