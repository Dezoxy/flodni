package daemon

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"

	"flodni/internal/config"
	"flodni/internal/promtext"
	"flodni/internal/usenet"
	"flodni/internal/usenetcache"
	"flodni/internal/warmup"
)

func TestUsenetCacheQuotaRequiresFileOptIn(t *testing.T) {
	const token = "fixture-control-token"
	h, path, _ := controlAPIServer(t, token, token)
	const pending = `{"usenet_cache_quota_mib":192,"api_token":"fixture-control-token"}`
	if code, _ := doControl(h, "/api/config", pending, token); code != http.StatusForbidden {
		t.Fatalf("setting the quota via the API returned %d", code)
	}
	if err := os.WriteFile(path, []byte(pending), 0600); err != nil {
		t.Fatal(err)
	}
	for _, post := range []string{`{"usenet_cache_quota_mib":0}`, `{}`, `{"usenet_cache_quota_mib":192}`, `{"usenet_cache_quota_mib":0}`} {
		if code, body := doControl(h, "/api/config", post, token); code != http.StatusOK {
			t.Fatalf("save of %s returned %d (%s)", post, code, body)
		}
		if got := loadCfg(t).UsenetCacheQuotaMiB; got != 192 {
			t.Fatalf("file quota = %d, want 192", got)
		}
	}
	if code, _ := doControl(h, "/api/config", `{"usenet_cache_quota_mib":193}`, token); code != http.StatusForbidden {
		t.Fatalf("changing the quota via the API returned %d", code)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/config", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var visible config.Config
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &visible) != nil ||
		visible.UsenetCacheQuotaMiB != 0 || strings.Contains(rec.Body.String(), token) {
		t.Fatalf("unexpected current config response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUsenetCacheQuotaPreservesPendingDisableInScopedMode(t *testing.T) {
	s := newScopedFixture(t, `,"usenet_cache_quota_mib":192`)
	const route = "/api/config"
	const running = `{"usenet_cache_quota_mib":192}`
	edit := strings.Replace(readCfgFile(t, s.cfgPath), `"usenet_cache_quota_mib":192`, `"usenet_cache_quota_mib":0`, 1)
	if err := os.WriteFile(s.cfgPath, []byte(edit), 0600); err != nil {
		t.Fatal(err)
	}
	if code, _ := s.do(http.MethodPost, route, s.fx.Token["library"], running); code != http.StatusForbidden {
		t.Fatalf("non-admin config save returned %d", code)
	}
	for _, post := range []string{running, `{}`, running} {
		if code, body := s.do(http.MethodPost, route, s.fx.Token["admin"], post); code != http.StatusOK {
			t.Fatalf("save of %s returned %d (%s)", post, code, body)
		}
		if file, running := loadCfg(t).UsenetCacheQuotaMiB, gc().UsenetCacheQuotaMiB; file != 0 || running != 192 {
			t.Fatalf("file quota = %d, running quota = %d, want 0 and 192", file, running)
		}
	}
}

func TestUsenetWindowCacheStartupValidation(t *testing.T) {
	state, source, index := t.TempDir(), t.TempDir(), t.TempDir()
	newDir := func(parent, name string) string {
		t.Helper()
		path := filepath.Join(parent, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	underSource, underState := newDir(source, "index"), newDir(state, "index")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(underSource, alias); err != nil {
		t.Fatal(err)
	}
	const limit = 192 << 20 // 16 GiB - 15 GiB - 832 MiB
	volume := warmup.AllocationSnapshot{Enabled: true, Available: true, LimitBytes: 16 << 30}
	lib, err := usenet.Open(filepath.Join(state, "usenet"), &mountArticles{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dir, reason              string
		torrentGiB, quotaMiB, wantSize int64
		unhealthy, noVolume            bool
	}{
		{"disabled", index, "", 15, 0, 0, false, false},
		{"at cap", index, "", 15, 192, limit, false, false},
		{"above cap", index, "quota_exceeds_media_allowance", 15, 193, 193 << 20, false, false},
		{"default torrent fallback", index, "quota_exceeds_media_allowance", 0, 1, 1 << 20, false, false},
		{"torrent conversion overflow", index, "quota_exceeds_media_allowance", math.MaxInt64, 1, 1 << 20, false, false},
		{"negative quota", index, "invalid_quota", 15, -1, 0, false, false},
		{"quota conversion overflow", index, "invalid_quota", 15, math.MaxInt64, 0, false, false},
		{"unavailable catalog", index, "usenet_unavailable", 15, 192, limit, true, false},
		{"missing guard", index, "volume_unavailable", 15, 192, limit, false, true},
		{"missing index setting", "", "unsafe_path", 15, 192, limit, false, false},
		{"relative index", "index", "unsafe_path", 15, 192, limit, false, false},
		{"index in source", underSource, "unsafe_path", 15, 192, limit, false, false},
		{"aliased index in source", alias, "unsafe_path", 15, 192, limit, false, false},
		{"index in state", underState, "unsafe_path", 15, 192, limit, false, false},
		{"index encloses source", filepath.Dir(source), "unsafe_path", 15, 192, limit, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := &usenetRuntime{enabled: true, library: lib}
			if tc.unhealthy {
				u.library = nil
				u.reason = "catalog_unavailable"
			}
			cfg := &config.Config{PhysicalSourcePath: source, WarmupDir: tc.dir, DiskWarmupQuotaGB: tc.torrentGiB, UsenetCacheQuotaMiB: tc.quotaMiB}
			snapshot := volume
			if tc.noVolume {
				snapshot = warmup.AllocationSnapshot{}
			}
			got := checkUsenetWindowCacheStartup(windowCacheQuotaStatus(cfg.UsenetCacheQuotaMiB), *cfg, state, u.library != nil, snapshot)
			if got.Enabled != (tc.quotaMiB != 0) || got.Ready || got.Reason != tc.reason || got.LimitBytes != tc.wantSize {
				t.Fatalf("unexpected startup check: %+v", got)
			}
			if cfg.DiskWarmupQuotaGB != tc.torrentGiB {
				t.Fatal("Usenet cache altered the torrent allowance")
			}
		})
	}
}

func TestUsenetWindowCacheUnverifiedVolumeLeavesLibraryUsable(t *testing.T) {
	newTestApp(t)
	withDirCache(t)
	state, source, cachePath := t.TempDir(), t.TempDir(), t.TempDir()
	lib, err := usenet.Open(filepath.Join(state, "usenet"), &mountArticles{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "torrent-directory"), 0700); err != nil {
		t.Fatal(err)
	}
	u := &usenetRuntime{enabled: true, library: lib}
	cfg := &config.Config{PhysicalSourcePath: source, WarmupDir: cachePath, CacheVolumeQuotaGiB: 16, DiskWarmupQuotaGB: 15, UsenetCacheQuotaMiB: 192}
	guard := warmup.OpenAllocationGuard(cachePath, cfg.CacheVolumeQuotaGiB)
	t.Cleanup(func() { _ = guard.Close() })
	u.openWindowCache(cfg, state, guard.Snapshot(), guard)
	if status := u.status(); status.Degraded || !status.Ready || status.WindowCache.Ready || status.WindowCache.Reason != "volume_unavailable" {
		t.Fatalf("the guarded cache should be unavailable on this path: %+v", status)
	}
	items, err := os.ReadDir(cachePath)
	if err != nil || len(items) != 0 {
		t.Fatalf("cache path was used without a verified guard: %v, %v", items, err)
	}
	if _, err := lib.Add(t.Context(), []byte(mountNZB)); err != nil {
		t.Fatalf("unavailable cache broke clear import: %v", err)
	}
	root := &VirtualMkvRoot{sourcePath: source, usenetReserved: true, usenet: lib}
	fs.NewNodeFS(root, &fs.Options{})
	entries := usenetEntries(t, root)
	if len(entries) != 2 || entries[0].Name != "torrent-directory" || entries[1].Name != "usenet" {
		t.Fatalf("unavailable cache affected the mount: %v", entries)
	}
}

func TestUsenetWindowCacheStatusAndPrometheus(t *testing.T) {
	const limit = 192 << 20
	store := &testUsenetWindowStore{closed: make(chan struct{}), stats: usenetcache.Stats{
		UsedBytes: 123, LimitBytes: limit, Hits: 1, Misses: 2, Writes: 3, Refusals: 4, Evictions: 5, Corrupt: 6,
	}}
	status := usenetWindowCacheStatus{Enabled: true, Ready: true}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := awaitUsenetWindowCacheStartup(ctx, limit, func() usenetWindowCacheStartup {
		return usenetWindowCacheStartup{status: status, store: store}
	})
	cancel()
	if got.store != store || !got.status.Ready {
		t.Fatalf("startup failed to hand off a ready store: %+v", got)
	}
	u := &usenetRuntime{windowCache: got.status, windowStore: got.store}
	t.Cleanup(u.closeWindowCache)
	newTestApp(t).usenet = u
	var metrics promtext.Writer
	collectUsenetProm(&metrics)
	if err := metrics.Err(); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"enabled 1", "ready 1", "used_bytes 123", "limit_bytes 201326592",
		"hits_total 1", "misses_total 2", "writes_total 3", "refusals_total 4", "evictions_total 5", "corrupt_total 6",
	} {
		if !strings.Contains(string(metrics.Bytes()), "\nflodni_usenet_window_cache_"+line+"\n") {
			t.Errorf("missing unlabelled metric sample %q in:\n%s", line, metrics.Bytes())
		}
	}
	rec := httptest.NewRecorder()
	u.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/library/nzb/status", nil))
	var response struct {
		WindowCache map[string]any `json:"window_cache"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" ||
		len(response.WindowCache) != 10 || response.WindowCache["hits"] != float64(1) ||
		response.WindowCache["ready"] != true || response.WindowCache["corrupt"] != float64(6) {
		t.Fatalf("unexpected cache status: %d %s", rec.Code, rec.Body.String())
	}
}

type testUsenetWindowStore struct {
	usenet.WindowStore
	closed chan struct{}
	stats  usenetcache.Stats
}

func (s *testUsenetWindowStore) Stats() usenetcache.Stats { return s.stats }
func (s *testUsenetWindowStore) Close() error {
	close(s.closed)
	return nil
}

func TestUsenetWindowCacheStartupRetiresLateStore(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		name := "deadline"
		if shutdown {
			name = "shutdown"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if !shutdown {
				deadlineCtx, stop := context.WithTimeout(ctx, 150*time.Millisecond)
				defer stop()
				ctx = deadlineCtx
			}
			entered, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			store := &testUsenetWindowStore{closed: make(chan struct{})}
			started := make(chan usenetWindowCacheStartup, 1)
			const limit = 192 << 20
			go func() {
				started <- awaitUsenetWindowCacheStartup(ctx, limit, func() usenetWindowCacheStartup {
					close(entered)
					<-release
					return usenetWindowCacheStartup{status: usenetWindowCacheStatus{Enabled: true, Ready: true, LimitBytes: limit}, store: store}
				})
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("startup worker did not run")
			}
			if shutdown {
				cancel()
			}
			select {
			case got := <-started:
				if got.store != nil || got.status.Ready || !got.status.Enabled || got.status.Reason != "startup_timeout" || got.status.LimitBytes != limit {
					t.Fatalf("startup returned the wrong unavailability result: %+v", got)
				}
			case <-time.After(time.Second):
				t.Fatal("startup waited on the stalled worker")
			}
			// Release the blocked open only after the daemon has its final status.
			release <- struct{}{}
			select {
			case <-store.closed:
			case <-time.After(time.Second):
				t.Fatal("a store returned after startup timed out was left open")
			}
		})
	}
}
