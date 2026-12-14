package daemon

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"flodni/internal/cache"
	"flodni/internal/config"
	"flodni/internal/library"
	"flodni/internal/lockmgr"
	"flodni/internal/vfs"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestSubtitlePlanDiskMountPrerequisites(t *testing.T) {
	useTestGlobals(t)
	for _, tt := range []struct {
		name      string
		hide      bool
		persist   bool
		directory string
		wantDisk  bool
		prepare   bool
		wantWarm  bool
	}{
		{name: "hiding disabled", persist: true, prepare: true, directory: "cache"},
		{name: "disk opt-out", hide: true, prepare: true, directory: "cache"},
		{name: "directory unset", hide: true, persist: true},
		{name: "directory unavailable", hide: true, persist: true, prepare: true, directory: "file"},
		{name: "root directory", hide: true, persist: true, directory: "/"},
		{name: "explicit opt-in", hide: true, persist: true, directory: "cache", wantDisk: true},
		{name: "warm opt-in", hide: true, persist: true, prepare: true, directory: "cache", wantDisk: true, wantWarm: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := t.TempDir()
			dir := tt.directory
			switch dir {
			case "cache":
				dir = base
			case "file":
				dir = filepath.Join(base, "file")
				if err := os.WriteFile(dir, []byte("fixture"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cfg := config.Config{HideEmbeddedSubtitles: tt.hide, PersistSubtitlePlans: tt.persist, PrepareSubtitlePlansOnAdd: tt.prepare, WarmupDir: dir}
			mount := newConfiguredSubtitleMount(&cfg, nil)
			t.Cleanup(func() { stopSubtitleMount(mount) })
			if (mount != nil) != tt.hide {
				t.Fatalf("subtitle mount present = %t, want %t", mount != nil, tt.hide)
			}
			if got := mount != nil && mount.disk != nil; got != tt.wantDisk {
				t.Fatalf("disk cache present = %t, want %t", got, tt.wantDisk)
			}
			if got := mount != nil && mount.warmOnAdd; got != tt.wantWarm {
				t.Fatalf("warm-on-add subtitle preparation active = %t, want %t", got, tt.wantWarm)
			}
			if tt.directory == "cache" && !tt.wantDisk {
				entries, err := os.ReadDir(dir)
				if err != nil || len(entries) != 0 {
					t.Fatalf("opted-out cache directory has %d entries, err = %v", len(entries), err)
				}
			}
		})
	}
}

func TestSubtitlePlanDiskPanelRoundTrip(t *testing.T) {
	for _, want := range []string{
		`type="checkbox" name="persist_subtitle_plans"`,
		`'persist_subtitle_plans',`,
		`Requires Hide embedded subtitles and a writable warmup_dir. Save and restart Flodni to apply.`,
	} {
		if !strings.Contains(string(settingsHTML), want) {
			t.Errorf("the settings panel lacks %q", want)
		}
	}
	handler, _, _ := controlAPIServer(t, "", "")
	const key = "persist_subtitle_plans"
	dir := t.TempDir()
	for _, tt := range []struct {
		name, setting string
		on            bool
	}{
		{name: "enable", setting: `,"persist_subtitle_plans":true`, on: true},
		{name: "omitted", on: true},
		{name: "disable", setting: `,"persist_subtitle_plans":false`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"hide_embedded_subtitles":true,"warmup_dir":%q,"log_level":"debug"%s}`, dir, tt.setting)
			if status, resp := doControl(handler, "/api/config", body, ""); status != http.StatusOK {
				t.Fatalf("save returned %d (%s)", status, resp)
			}
			saved, err := config.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if saved.PersistSubtitlePlans != tt.on || !saved.HideEmbeddedSubtitles || saved.WarmupDir != dir || saved.LogLevel != "debug" {
				t.Fatal("enabled value or neighboring settings were lost on save")
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
			var values map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &values); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || string(values[key]) != fmt.Sprint(tt.on) {
				t.Fatalf("panel GET status = %d, value = %s, want %t", rec.Code, values[key], tt.on)
			}
		})
	}
}

func TestPrepareSubtitlePlansOnAddPanelRoundTrip(t *testing.T) {
	const key = "prepare_subtitle_plans_on_add"
	for _, want := range []string{
		`type="checkbox" name="prepare_subtitle_plans_on_add"`,
		`'prepare_subtitle_plans_on_add',`,
		`Requires warm on add, subtitle hiding, persistent plans and a writable warmup_dir. Save and restart Flodni to apply.`,
	} {
		if !strings.Contains(string(settingsHTML), want) {
			t.Errorf("the settings panel lacks %q", want)
		}
	}
	handler, _, _ := controlAPIServer(t, "", "")
	for _, tt := range []struct {
		name, setting string
		on            bool
	}{
		{name: "enable", setting: `{"prepare_subtitle_plans_on_add":true}`, on: true},
		{name: "omitted", setting: `{}`, on: true},
		{name: "disable", setting: `{"prepare_subtitle_plans_on_add":false}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if status, resp := doControl(handler, "/api/config", tt.setting, ""); status != http.StatusOK {
				t.Fatalf("save returned %d (%s)", status, resp)
			}
			saved, err := config.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if saved.PrepareSubtitlePlansOnAdd != tt.on {
				t.Fatalf("saved = %t, want %t", saved.PrepareSubtitlePlansOnAdd, tt.on)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/config", nil))
			var values map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &values); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || string(values[key]) != fmt.Sprint(tt.on) {
				t.Fatalf("panel GET status = %d, value = %s, want %t", rec.Code, values[key], tt.on)
			}
		})
	}
}

func TestSubtitlePlanMaintenanceRequiresFileOptIn(t *testing.T) {
	handler, path, _ := controlAPIServer(t, "", "")
	const enabled = `{"subtitle_plan_maintenance":true}`
	if code, _ := doControl(handler, "/api/config", enabled, ""); code != http.StatusForbidden {
		t.Fatalf("enabling maintenance via the panel returned %d", code)
	}
	if err := os.WriteFile(path, []byte(enabled), 0600); err != nil {
		t.Fatal(err)
	}
	// Both an older client and a panel echoing the pre-restart value must
	// retain the choice the operator just made in the configuration file.
	for _, post := range []string{`{"subtitle_plan_maintenance":false}`, `{}`, enabled} {
		if code, _ := doControl(handler, "/api/config", post, ""); code != http.StatusOK {
			t.Fatalf("preserving the startup setting returned %d", code)
		}
		if !loadCfg(t).SubtitlePlanMaintenance {
			t.Fatalf("save of %s dropped the file opt-in", post)
		}
	}
}

func TestCacheVolumeQuotaRequiresFileOptIn(t *testing.T) {
	handler, path, _ := controlAPIServer(t, "", "")
	const enabled = `{"cache_volume_quota_gib":200,"disk_warmup_quota_gb":198}`
	if code, _ := doControl(handler, "/api/config", enabled, ""); code != http.StatusForbidden {
		t.Fatalf("panel enabled a volume limit with HTTP %d", code)
	}
	if err := os.WriteFile(path, []byte(enabled), 0600); err != nil {
		t.Fatal(err)
	}
	for _, post := range []string{`{"cache_volume_quota_gib":0}`, `{}`, enabled} {
		if code, _ := doControl(handler, "/api/config", post, ""); code != http.StatusOK {
			t.Fatalf("preserving the startup setting returned %d", code)
		}
		if got := loadCfg(t).CacheVolumeQuotaGiB; got != 200 {
			t.Fatalf("saved volume limit = %d, want 200", got)
		}
	}
	if code, _ := doControl(handler, "/api/config", `{"cache_volume_quota_gib":201}`, ""); code != http.StatusForbidden {
		t.Fatalf("panel raised a volume limit with HTTP %d", code)
	}
}

// Use a real stub size. Only the headers are needed to plan the view, so a
// size-declared Void represents the remaining bytes without allocating them.
func subtitleLayerMedia(t *testing.T) (data []byte, size, trackOffset int64) {
	t.Helper()
	data, trackType := subtitleViewFixture(t)
	size = vfs.MinFileSize
	data = append(data, 0xec) // Void ID; the following size uses a four-byte VINT.
	data = binary.BigEndian.AppendUint32(data, 1<<28|uint32(size-int64(len(data))-4))
	data = append(data, make([]byte, 12)...) // allow the parser's header-sized read window
	return data, size, int64(trackType)
}

func subtitleLayerMount(t *testing.T, cfg *config.Config, source string, files []library.TorrentFile) (*VirtualMkvRoot, *fakeEngine) {
	t.Helper()
	engine := useEngineReadPath(t)
	useEngineFiles(t, files)
	prevPolicy, prevLive, prevLength := coldRelease, torrentLive, residentColdFileLength
	coldRelease = func(string) bool { return true }
	torrentLive = func(string) bool { return true }
	residentColdFileLength = func(string, int) (int64, bool) { return 0, false }
	t.Cleanup(func() { coldRelease, torrentLive, residentColdFileLength = prevPolicy, prevLive, prevLength })
	prevCache, prevLock := metaCache, globalLockManager
	metaCache = cache.NewLRUCache(1<<20, time.Minute)
	globalLockManager = lockmgr.NewLockManager(time.Minute)
	t.Cleanup(func() {
		globalLockManager.Stop()
		metaCache, globalLockManager = prevCache, prevLock
	})
	root := &VirtualMkvRoot{sourcePath: source, subtitleMount: newConfiguredSubtitleMount(cfg, nil)}
	t.Cleanup(func() { stopSubtitleMount(root.subtitleMount) })
	fs.NewNodeFS(root, &fs.Options{})
	return root, engine
}

func subtitleLayerOpen(t *testing.T, root *VirtualMkvRoot, name string) *MkvHandle {
	t.Helper()
	node, errno := root.Lookup(t.Context(), name, &fuse.EntryOut{})
	if errno != 0 {
		t.Fatalf("lookup %s: %v", name, errno)
	}
	return openColdScan(t, node.Operations().(*VirtualMkvNode))
}

func TestSubtitlePlanLayersAcrossMountRestartAndReplacement(t *testing.T) {
	data, size, trackOffset := subtitleLayerMedia(t)
	cfg := config.Config{HideEmbeddedSubtitles: true, PersistSubtitlePlans: true, WarmupDir: t.TempDir()}
	source := t.TempDir()
	const name = "episode.mkv"
	path := filepath.Join(source, name)
	files := []library.TorrentFile{{Index: 1, Path: name, Length: size}}
	writeStub(t, path, testHash, size)
	metadataUnavailable := errors.New("fixture metadata unavailable")
	onlyMediaByte := func(_ int, off int64, p []byte) (int, error) {
		if off == trackOffset && len(p) == 1 {
			p[0] = data[trackOffset]
			return 1, nil
		}
		return 0, metadataUnavailable
	}
	var projected byte
	t.Run("resume preparation before persisting the plan", func(t *testing.T) {
		root, engine := subtitleLayerMount(t, &cfg, source, files)
		failed := false
		engine.blockFn = func(_ int, off int64, p []byte) (int, error) {
			if off == 0 && len(p) > 4 && !failed {
				failed = true // The magic was read. Fail the subsequent header range.
				return copy(p[:1], data), io.ErrUnexpectedEOF
			}
			if off >= 0 && off+int64(len(p)) <= int64(len(data)) {
				return copy(p, data[off:]), nil
			}
			return 0, metadataUnavailable
		}
		disk := root.subtitleMount.disk
		if disk == nil {
			t.Fatal("the requested persistent cache did not start")
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		first := subtitleLayerOpen(t, root, name)
		if result, errno := first.Read(ctx, make([]byte, 1), trackOffset); !failed || errno != syscall.EIO || result != nil {
			t.Fatalf("interrupted preparation returned %v, %v; want EIO without bytes", result, errno)
		}
		key := first.subtitleTarget()
		if key != (subtitleFileKey{hash: testHash, fileID: 1, size: size}) {
			t.Fatalf("failed read has unexpected identity %+v", key)
		}
		if !disk.drain(ctx) {
			t.Fatal("the disk cache did not drain after the failed read")
		}
		if p, hit := disk.load(ctx, key); hit || p != nil {
			t.Fatalf("failed preparation persisted a projection or no-op: %v, hit=%v", p, hit)
		}

		before := len(engine.blockCalls())
		projected = readBytes(t, first, 1, trackOffset)[0]
		if projected == data[trackOffset] {
			t.Fatal("the retried read did not apply a subtitle projection")
		}
		for _, call := range engine.blockCalls()[before:] {
			if call.off == 0 && call.n == 4 {
				t.Fatal("the retried preparation fetched the magic again")
			}
		}
		if !disk.drain(ctx) {
			t.Fatal("the disk cache did not drain after successful preparation")
		}
		p, hit := disk.load(ctx, key)
		if !hit || p == nil {
			t.Fatalf("successful preparation did not persist its projection: %v, hit=%v", p, hit)
		}
		cached := []byte{data[trackOffset]}
		p.Apply(cached, trackOffset)
		if cached[0] != projected {
			t.Fatalf("persisted projection gave 0x%x, want 0x%x", cached[0], projected)
		}
		// A new handle reuses the mount plan even when only the requested raw
		// byte remains available from the source.
		engine.blockFn = onlyMediaByte
		before = len(engine.blockCalls())
		if got := readBytes(t, subtitleLayerOpen(t, root, name), 1, trackOffset)[0]; got != projected {
			t.Fatalf("second handle got 0x%x, want 0x%x", got, projected)
		}
		if n := len(engine.blockCalls()) - before; n != 1 {
			t.Fatalf("second handle made %d engine reads, want one raw byte read", n)
		}
	})
	t.Run("use committed plan on a fresh mount", func(t *testing.T) {
		root, engine := subtitleLayerMount(t, &cfg, source, files)
		engine.blockFn = onlyMediaByte
		if got := readBytes(t, subtitleLayerOpen(t, root, name), 1, trackOffset)[0]; got != projected {
			t.Fatalf("after restart got 0x%x, want 0x%x", got, projected)
		}
		if calls := engine.blockCalls(); len(calls) != 1 || calls[0].off != trackOffset || calls[0].n != 1 {
			t.Fatalf("restart made engine reads %+v, want only the requested raw byte", calls)
		}
	})
	t.Run("opt-out cannot use an existing plan on disk", func(t *testing.T) {
		disabled := cfg
		disabled.PersistSubtitlePlans = false
		root, engine := subtitleLayerMount(t, &disabled, source, files)
		engine.blockFn = onlyMediaByte
		h := subtitleLayerOpen(t, root, name)
		got, errno := h.Read(t.Context(), make([]byte, 1), trackOffset)
		if errno != syscall.EIO || got != nil || len(engine.blockCalls()) < 2 {
			t.Fatalf("opted-out read = (%v, %v), engine reads %+v; want a failed metadata probe", got, errno, engine.blockCalls())
		}
	})
	t.Run("same-path replacement uses the new torrent identity", func(t *testing.T) {
		const replacementHash = "abcdef0123456789abcdef0123456789abcdef01"
		writeStub(t, path, replacementHash, size)
		root, engine := subtitleLayerMount(t, &cfg, source, files)
		// The same offset is an audio track in the new torrent, so the old
		// subtitle plan would visibly corrupt it.
		replacement := append([]byte(nil), data...)
		replacement[trackOffset] = 0x02
		engine.blockFn = func(_ int, off int64, p []byte) (int, error) {
			if off >= 0 && off+int64(len(p)) <= int64(len(replacement)) {
				return copy(p, replacement[off:]), nil
			}
			return 0, metadataUnavailable
		}
		if got := readBytes(t, subtitleLayerOpen(t, root, name), 1, trackOffset)[0]; got != replacement[trackOffset] {
			t.Fatalf("replacement track type got 0x%x, want 0x%x", got, replacement[trackOffset])
		}
		calls := engine.blockCalls()
		if len(calls) < 2 || calls[0].hash != replacementHash {
			t.Fatalf("replacement did not consult its actual source: %+v", calls)
		}
	})
	t.Run("malformed Matroska does not persist a no-op", func(t *testing.T) {
		const malformedHash = "abcdef0123456789abcdef0123456789abcdef02"
		writeStub(t, path, malformedHash, size)
		root, engine := subtitleLayerMount(t, &cfg, source, files)
		malformed := append([]byte(nil), data...)
		malformed[4] = 0 // Valid EBML magic with an invalid size VINT.
		engine.blockFn = func(_ int, off int64, p []byte) (int, error) {
			if off >= 0 && off+int64(len(p)) <= int64(len(malformed)) {
				return copy(p, malformed[off:]), nil
			}
			return 0, metadataUnavailable
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		handle := subtitleLayerOpen(t, root, name)
		if result, errno := handle.Read(ctx, make([]byte, 1), trackOffset); errno != syscall.EIO || result != nil {
			t.Fatalf("malformed preparation returned %v, %v; want EIO without bytes", result, errno)
		}
		disk := root.subtitleMount.disk
		if disk == nil || !disk.drain(ctx) {
			t.Fatal("the disk cache did not drain after malformed preparation")
		}
		if p, hit := disk.load(ctx, handle.subtitleTarget()); hit || p != nil {
			t.Fatalf("malformed Matroska persisted a projection or no-op: %v, hit=%v", p, hit)
		}
	})
}
