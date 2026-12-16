package daemon

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"

	"flodni/internal/promtext"
	"flodni/internal/usenet"
	"flodni/internal/usenetcache"
)

func TestUsenetWarmOnAddIsStartupOnly(t *testing.T) {
	const route = "/api/config"
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprint(enabled), func(t *testing.T) {
			setting := fmt.Sprintf(`"usenet_warm_on_add":%t`, enabled)
			change := fmt.Sprintf(`"usenet_warm_on_add":%t`, !enabled)
			s := newScopedFixture(t, ","+setting)
			if code, _ := s.do(http.MethodPost, route, s.fx.Token["admin"], "{"+change+"}"); code != http.StatusForbidden {
				t.Fatalf("an API edit returned %d", code)
			}
			edit := strings.Replace(readCfgFile(t, s.cfgPath), setting, change, 1)
			if err := os.WriteFile(s.cfgPath, []byte(edit), 0600); err != nil {
				t.Fatal(err)
			}
			for _, post := range []string{"{" + setting + "}", `{}`, "{" + change + "}", "{" + setting + "}"} {
				if code, body := s.do(http.MethodPost, route, s.fx.Token["admin"], post); code != http.StatusOK {
					t.Fatalf("save of %s returned %d (%s)", post, code, body)
				}
				if file, running := loadCfg(t).UsenetWarmOnAdd, gc().UsenetWarmOnAdd; file == enabled || running != enabled {
					t.Fatalf("file and running opt-ins are %t and %t, want %t and %t", file, running, !enabled, enabled)
				}
			}
		})
	}
}

func TestUsenetWarmupYieldChecksCurrentTorrentActivity(t *testing.T) {
	a := newTestApp(t)
	if usenetWarmupBusy() {
		t.Fatal("idle daemon reported foreground activity")
	}
	const file = "/m/fixture.mkv"
	a.activePumps.Store(file, &NativePumpState{})
	if !usenetWarmupBusy() {
		t.Error("a just-started torrent pump did not pause Usenet warmup")
	}
	a.activePumps.Delete(file)
	confirmPlayback(file)
	if usenetWarmupBusy() {
		t.Error("a restored torrent registry entry without a handle blocked warmup")
	}
	h := newTestHandle(file)
	registerHandle(t, h)
	if !usenetWarmupBusy() {
		t.Error("torrent registry playback did not pause Usenet warmup")
	}
	a.playbackRegistry.Delete(file)
	started := time.Now()
	fuseReadsInFlight.Store(&started, struct{}{})
	if !usenetWarmupBusy() {
		t.Error("an in-flight FUSE read did not pause Usenet warmup")
	}
	fuseReadsInFlight.Delete(&started)
	if usenetWarmupBusy() {
		t.Error("released foreground work left warmup paused")
	}
}

func TestUsenetWarmupSkipsUnavailableCache(t *testing.T) {
	u := &usenetRuntime{}
	u.startWindowWarmup(false)
	if status := u.status(); status != (usenetStatus{}) {
		t.Fatalf("unconfigured Usenet status: %+v", status)
	}
	reader := &usenetRuntime{enabled: true}
	reader.startWindowWarmup(false)
	if status := reader.status().WindowWarmup; status.Enabled || status.Ready || status.Reason != "disabled" {
		t.Fatalf("disabled warmup status with Usenet configured: %+v", status)
	}
	u.startWindowWarmup(true)
	if status := u.status().WindowWarmup; !status.Enabled || status.Ready || status.Reason != "cache_unavailable" {
		t.Fatalf("warmup status without a cache: %+v", status)
	}
	u.stopWindowWarmup() // Shutdown without starting must be safe.
}

type warmTestRecord struct {
	offset int64
	data   []byte
}

type warmTestStore struct {
	mu      sync.Mutex
	records map[[32]byte]warmTestRecord
}

func (*warmTestStore) CanSave(context.Context, [32]byte, int64, int64) bool { return true }
func (*warmTestStore) Stats() usenetcache.Stats                             { return usenetcache.Stats{} }
func (*warmTestStore) Close() error                                         { return nil }

func (s *warmTestStore) Load(_ context.Context, key [32]byte) (int64, []byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[key]
	return record.offset, record.data, ok
}

func (s *warmTestStore) Save(_ context.Context, key [32]byte, offset int64, data []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[key] = warmTestRecord{offset, data}
	return true
}

func TestUsenetWarmupFUSEHandlesHoldUntilLastRelease(t *testing.T) {
	newTestApp(t)
	ctx := t.Context()
	dir := t.TempDir()
	store := &warmTestStore{records: make(map[[32]byte]warmTestRecord)}
	seed, err := usenet.Open(dir, &mountArticles{})
	if err != nil {
		t.Fatal(err)
	}
	seed.SetWindowStore(store)
	release, err := seed.Add(ctx, []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	// The reopened library can use a maintenance-capable provider without
	// dialing it: the fixture's bytes are already in the test window store.
	provider, err := usenet.NewProviderWithConnections(ctx, "127.0.0.1:1", "fixture", "fixture", 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	lib, err := usenet.Open(dir, provider)
	if err != nil {
		t.Fatal(err)
	}
	lib.SetWindowStore(store)
	u := &usenetRuntime{library: lib, windowCache: usenetWindowCacheStatus{Ready: true}, windowStore: store}
	u.startWindowWarmup(true)
	t.Cleanup(u.stopWindowWarmup)
	assertPaused := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for {
			status := u.status().WindowWarmup
			if !status.Enabled || !status.Ready || status.Queued != 0 || status.FetchStarts != 0 {
				t.Fatalf("unexpected warmer readiness or work: %+v", status)
			}
			if status.Paused == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("warmer paused = %t, want %t", status.Paused, want)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	node := &usenetVideo{lib: lib, file: lib.Get(release.ID).Files[0]}
	assertPaused(false)
	if _, _, errno := node.Open(ctx, syscall.O_WRONLY); errno != syscall.EROFS {
		t.Fatalf("write open returned %v", errno)
	}
	interrupted, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, errno := node.Open(interrupted, syscall.O_RDONLY); errno != syscall.EINTR {
		t.Fatalf("interrupted open returned %v", errno)
	}
	assertPaused(false)
	open := func() fs.FileHandle {
		t.Helper()
		h, _, errno := node.Open(ctx, syscall.O_RDONLY)
		if errno != 0 {
			t.Fatalf("read open returned %v", errno)
		}
		return h
	}
	first, second := open(), open()
	assertPaused(true)
	var reads sync.WaitGroup
	for _, h := range []fs.FileHandle{first, second} {
		reads.Go(func() {
			result, errno := node.Read(ctx, h, make([]byte, 4), 0)
			if errno != 0 {
				t.Errorf("warm Usenet FUSE read: %v", errno)
				return
			}
			defer result.Done()
			if got, status := result.Bytes(nil); string(got) != "\x1a\x45\xdf\xa3" || status != 0 {
				t.Errorf("read bytes %q, status %v", got, status)
			}
		})
	}
	reads.Wait()
	for _, h := range []fs.FileHandle{first, first} {
		if errno := h.(fs.FileReleaser).Release(ctx); errno != 0 {
			t.Fatalf("release returned %v", errno)
		}
	}
	assertPaused(true)
	if errno := second.(fs.FileReleaser).Release(ctx); errno != 0 {
		t.Fatalf("last release returned %v", errno)
	}
	assertPaused(false)
}

func TestUsenetWarmupPrometheusHasOnlyAggregateSamples(t *testing.T) {
	status := usenetWindowWarmupStatus{Enabled: true, Ready: true, WindowWarmStats: usenet.WindowWarmStats{
		Queued: 1, Inflight: true, Paused: true, Enqueued: 2, Dropped: 3,
		Completed: 4, Skipped: 5, Failed: 6, Pauses: 7, FetchStarts: 8,
		EstimatedBytes: 9, Canceled: 10, FetchedBytes: 11,
	}}
	var metrics promtext.Writer
	collectUsenetWindowWarmupProm(&metrics, status)
	if err := metrics.Err(); err != nil {
		t.Fatal(err)
	}
	for _, sample := range []string{
		"enabled 1", "ready 1", "queued 1", "inflight 1", "paused 1", "enqueued_total 2", "dropped_total 3",
		"completed_total 4", "skipped_total 5", "failed_total 6", "pauses_total 7", "fetch_starts_total 8",
		"estimated_bytes_total 9", "canceled_total 10", "fetched_bytes_total 11",
	} {
		if !strings.Contains(string(metrics.Bytes()), "\nflodni_usenet_window_warmup_"+sample+"\n") {
			t.Errorf("missing unlabelled sample %q:\n%s", sample, metrics.Bytes())
		}
	}
}
