package daemon

import (
	"context"
	"fmt"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/storage/torrstor"
)

// The engine-side counters are exposed with every label combination from the start, and the
// existing refetch total keeps its name next to the split.
func TestEngineCacheSeriesFromStart(t *testing.T) {
	body := scrape(t).Body.String()
	var want []string
	for _, z := range torrstor.EvictionZoneNames {
		for _, r := range torrstor.EvictionReaderBuckets {
			want = append(want, fmt.Sprintf(`flodni_engine_cache_evictions_total{zone=%q,readers=%q}`, z, r))
		}
	}
	for _, r := range torr.StreamEndNames {
		want = append(want, fmt.Sprintf(`flodni_engine_stream_ends_total{reason=%q}`, r))
	}
	for _, r := range torrstor.RefetchReaderNames {
		want = append(want, fmt.Sprintf(`flodni_engine_refetched_bytes_total{reader=%q}`, r))
	}
	want = append(want, `flodni_readahead_refetched_bytes_total`)
	for _, w := range want {
		if !strings.Contains(body, w+" ") {
			t.Errorf("series missing: %s", w)
		}
	}
	for fam, words := range map[string][]string{
		"flodni_engine_cache_evictions_total": {"at or after", "current offset", "unread"},
		"flodni_engine_refetched_bytes_total": {"open-ended reader", "any"},
		"flodni_engine_stream_ends_total":     {"Open-ended"},
	} {
		found := false
		for _, line := range strings.Split(body, "\n") {
			if !strings.HasPrefix(line, "# HELP "+fam+" ") {
				continue
			}
			found = true
			for _, w := range words {
				if !strings.Contains(line, w) {
					t.Errorf("HELP of %s lacks %q: %s", fam, w, line)
				}
			}
		}
		if !found {
			t.Errorf("no HELP for %s", fam)
		}
	}
}

func TestEngineContentionSeries(t *testing.T) {
	body := scrape(t).Body.String()
	check := func(name, typ, key string, values ...string) {
		t.Helper()
		name = "flodni_" + name
		if !strings.Contains(body, "# TYPE "+name+" "+typ+"\n") || !strings.Contains(body, "# HELP "+name+" ") {
			t.Errorf("missing type/help for %s", name)
		}
		if n := strings.Count(body, "\n"+name+"{"); n != len(values) {
			t.Errorf("%s has %d samples, want %d", name, n, len(values))
		}
		for _, v := range values {
			if !strings.Contains(body, fmt.Sprintf("\n%s{%s=%q} ", name, key, v)) {
				t.Errorf("missing %s %s=%q", name, key, v)
			}
		}
	}
	check("cache_buffer_bytes", "gauge", "holder", "piece_complete", "piece_partial", "piece_free",
		"readahead", "readahead_pool", "readahead_copy", "demand", "pump", "prefetch", "warmup_write")
	check("engine_cache_accounted_bytes", "gauge", "state", "complete", "partial")
	check("demand_fetches_in_flight", "gauge", "kind", "ahead", "direct", "subtitle")
	check("demand_fetch_attempts_total", "counter", "attempt", "initial", "retry")
	check("readahead_discarded_fills_total", "counter", "source", "demand", "pump", "prefetch")
	check("engine_waiters", "gauge", "resource", "data_slot", "wake_lifecycle")
	for _, name := range []string{"flodni_engine_waits_total", "flodni_engine_wait_seconds_total"} {
		if !strings.Contains(body, "# TYPE "+name+" counter\n") || strings.Count(body, "\n"+name+"{") != 6 {
			t.Errorf("missing wait series for %s", name)
		}
		for _, resource := range []string{"data_slot", "wake_lifecycle"} {
			for _, result := range []string{"acquired", "cancelled", "timeout"} {
				if !strings.Contains(body, fmt.Sprintf("\n%s{resource=%q,result=%q} ", name, resource, result)) {
					t.Errorf("missing %s %s %s", name, resource, result)
				}
			}
		}
	}
}

func checkFetchAttempts(t *testing.T, initial, retries int64) {
	t.Helper()
	i, r := fetchMetrics.initial.Load(), fetchMetrics.retries.Load()
	t.Cleanup(func() {
		if got, again := fetchMetrics.initial.Load()-i, fetchMetrics.retries.Load()-r; got != initial || again != retries {
			t.Errorf("initial/retries = %d/%d, want %d/%d", got, again, initial, retries)
		}
		for k := range fetchMetrics.inFlight {
			if fetchMetrics.inFlight[k].Load() != 0 {
				t.Errorf("demand kind %d still in flight", k)
			}
		}
		if fetchMetrics.buffers[loanDemand].Load() != 0 {
			t.Error("demand buffer retained")
		}
	})
}

func TestFetchMetricsDirectDemand(t *testing.T) {
	node, engine := useColdScan(t, true, 1)
	h := openColdScan(t, node)
	checkFetchAttempts(t, 2, 1)
	engine.blockFn = func(i int, off int64, p []byte) (int, error) {
		kind := demandDirect
		if i == 2 {
			kind = demandSubtitle
		}
		if fetchMetrics.inFlight[kind].Load() != 1 || fetchMetrics.buffers[loanDemand].Load() != 0 {
			t.Errorf("call %d has wrong demand or loan count", i)
		}
		if i == 0 {
			return 0, syscall.EIO
		}
		fillPattern(p, off)
		return len(p), nil
	}
	readColdScan(t, h, 0, 256<<10)
	probe := subtitleProbe{ctx: t.Context(), h: h, hash: h.hash, fileID: h.fileID}
	if n, err := probe.ReadAt(make([]byte, 4), 2); n != 4 || err != nil {
		t.Fatalf("subtitle demand = %d, %v", n, err)
	}
}

func TestEngineWaitDataSlot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		useFreshReadPath(t)
		masterDataSemaphore = make(chan struct{}, 1)
		want := dataSlotWaits.Snapshot()
		if errno := acquireDataSlot(t.Context(), nil); errno != 0 || dataSlotWaits.Snapshot() != want {
			t.Fatal("immediate slot acquisition recorded a wait")
		}
		cancelled, stop := context.WithCancel(t.Context())
		stop()
		if errno := acquireDataSlot(cancelled, nil); errno != syscall.EINTR || dataSlotWaits.Snapshot() != want {
			t.Fatal("already cancelled read recorded a wait")
		}
		for i, errno := range []syscall.Errno{0, syscall.EINTR, syscall.ETIMEDOUT} {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan syscall.Errno, 1)
			go func() { done <- acquireDataSlot(ctx, time.After(time.Second)) }()
			synctest.Wait()
			if got := dataSlotWaits.Snapshot(); got.Waiters != want.Waiters+1 || got.Counts != want.Counts {
				t.Fatal("saturated slot should have one queued waiter")
			}
			elapsed := 250 * time.Millisecond
			time.Sleep(elapsed)
			switch errno {
			case 0:
				<-masterDataSemaphore
			case syscall.EINTR:
				cancel()
			case syscall.ETIMEDOUT:
				elapsed = time.Second
			}
			if got := <-done; got != errno {
				t.Fatalf("got errno %v, want %v", got, errno)
			}
			cancel()
			want.Counts[i]++
			want.Nanos[i] += int64(elapsed)
			if got := dataSlotWaits.Snapshot(); got != want || len(masterDataSemaphore) != 1 {
				t.Fatalf("slot wait = %+v want %+v and one held slot", got, want)
			}
		}
		<-masterDataSemaphore
	})
}

func TestFetchMetricsCancelledHeadKeepsLoanUntilDone(t *testing.T) {
	fe := useEngineReadPath(t)
	checkFetchAttempts(t, 1, 0)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := engineHandle("/test/private-fixture.mkv", 100*mb)
	var finish func()
	fe.aheadFn = func(_ int, _ int64, _, _ []byte, fill func(int, bool, error)) (int, error) {
		finish = func() { fill(0, true, context.Canceled) }
		cancel()
		return 0, ctx.Err()
	}
	if _, errno := h.Read(ctx, make([]byte, 256<<10), 50*mb); errno != syscall.EINTR {
		t.Fatalf("cancelled read = %v", errno)
	}
	check := func(n int) {
		t.Helper()
		body := scrape(t).Body.String()
		if !strings.Contains(body, fmt.Sprintf("flodni_demand_fetches_in_flight{kind=\"ahead\"} %d\n", n)) ||
			!strings.Contains(body, fmt.Sprintf("flodni_cache_buffer_bytes{holder=\"demand\"} %d\n", n*8<<20)) {
			t.Errorf("missing %d outstanding ahead loans", n)
		}
		if strings.Contains(body, h.path) || strings.Contains(body, testHash) {
			t.Error("scrape exposed synthetic identity")
		}
	}
	check(1)
	finish()
	check(0)
}
