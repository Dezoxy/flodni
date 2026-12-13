package daemon

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/mkvfilter"
	"flodni/internal/promtext"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

type subtitleWarmFixture struct {
	mount *subtitleMount
	key   subtitleFileKey
	path  string
	slot  *subtitleWarmAdd
}

func setupSubtitleWarm(t *testing.T, size int64) subtitleWarmFixture {
	t.Helper()
	useTestGlobals(t)
	playbackOpenSetup(t)
	prevSource := physicalSourcePath
	physicalSourcePath = t.TempDir()
	t.Cleanup(func() { physicalSourcePath = prevSource })
	prevPolicy, prevUnavailable := coldRelease, warmPolicyUnavailable.Swap(false)
	coldRelease = func(string) bool { return false }
	t.Cleanup(func() {
		coldRelease = prevPolicy
		warmPolicyUnavailable.Store(prevUnavailable)
	})

	cacheDir := t.TempDir()
	c := *gc()
	c.HideEmbeddedSubtitles, c.PersistSubtitlePlans, c.PrepareSubtitlePlansOnAdd, c.WarmOnAdd = true, true, true, true
	c.WarmupDir = cacheDir
	globalConfig.Store(&c)
	mount := newConfiguredSubtitleMount(&c, nil)
	if mount == nil || mount.disk == nil || !mount.warmOnAdd {
		t.Fatal("configured mount did not enable local preparation")
	}
	app.subtitlePlanMount.Store(mount)
	t.Cleanup(func() { stopSubtitleMount(mount) })
	key := subtitleFileKey{hash: testHash, fileID: 1, size: size}
	path := filepath.Join(physicalSourcePath, "movies", "test.mkv")
	writeStub(t, path, key.hash, size)
	return subtitleWarmFixture{mount: mount, key: key, path: path, slot: newSubtitleWarmAdd(nil)}
}

func TestSubtitleWarmOnAddPreparesFirstReadWithoutEngineFetch(t *testing.T) {
	engine := useEngineReadPath(t)
	data, size, trackOffset := subtitleLayerMedia(t)
	fx := setupSubtitleWarm(t, size)
	projection, err := mkvfilter.Plan(bytes.NewReader(data), size)
	if err != nil || projection == nil {
		t.Fatalf("fixture plan: projection=%v err=%v", projection, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	x := warmIndex(t)
	deps := addWarmerDeps(x, stop)
	if deps.AfterAddFill == nil {
		t.Fatal("the daemon did not wire the warm-on-add callback")
	}
	var filled, recorded atomic.Bool
	deps.Live = func(string) bool { return true }
	deps.Fill = func(req warmup.FillRequest) (warmup.FillResult, error) {
		filled.Store(req.Key.Hash == fx.key.hash && req.Key.FileIdx == fx.key.fileID && req.FileSize == size)
		return warmup.FillResult{AlreadyWarm: true}, nil
	}
	recordUpdate := deps.Record
	deps.Record = func(u warmer.Update) {
		recordUpdate(u)
		recorded.Store(u.Key.Hash == fx.key.hash && u.ClearQueued)
	}
	fx.slot.prepare = func(_ context.Context, key subtitleFileKey, _ *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		if !filled.Load() || !recorded.Load() || key != fx.key {
			t.Error("subtitle preparation ran before the recorded warm fill")
			return nil, errors.New("misordered warm add")
		}
		return projection, nil
	}
	done := make(chan struct{}, 1)
	deps.AfterAddFill = func(k warmup.FileKey, size int64, path string, stop func() bool) {
		fx.slot.afterFill(k, size, path, stop)
		done <- struct{}{}
	}
	// A prior read paused at its first unavailable metadata range. The
	// next FUSE reader must use the newly persisted plan.
	parked := newSubtitlePreparation(size)
	fx.mount.plans.mu.Lock()
	fx.mount.plans.park(fx.key, parked)
	fx.mount.plans.mu.Unlock()
	previous := addWarmer
	addWarmer = warmer.New(deps)
	t.Cleanup(func() { addWarmer = previous })
	onLibraryAdded(fx.key.hash, []library.AddedFile{{Path: fx.path, FileIndex: fx.key.fileID, Size: fx.key.size}})
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("warm on add did not prepare subtitles")
	}
	if _, hit, err := fx.mount.disk.lookupStored(ctx, fx.key); err != nil || !hit {
		t.Fatalf("warm-on-add plan: hit=%v err=%v", hit, err)
	}
	if parked.next != nil {
		t.Fatal("idle parser remained after its plan was stored")
	}

	engine.blockContextFn = func(context.Context, string, int, int64, []byte) (int, error) {
		t.Error("prepared first read requested verified torrent metadata")
		return 0, errors.New("unexpected torrent read")
	}
	fakeReadInner(t, data, 1)
	handle := engineHandle("/virtual/movies/test.mkv", size)
	handle.hash, handle.fileID = fx.key.hash, fx.key.fileID
	handle.subtitleView = newSubtitleView(fx.mount)
	t.Cleanup(handle.cancelSubtitleView)
	if got := readBytes(t, handle, 1, trackOffset); got[0] != 0x21 {
		t.Fatalf("persistent plan projected track type %#x", got)
	}
}

func TestSubtitleWarmOnAddRefusesIneligibleCandidates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*testing.T, *subtitleWarmFixture)
		want   subtitleWarmOutcome
		stop   bool
	}{
		{"disabled", func(_ *testing.T, f *subtitleWarmFixture) { f.mount.warmOnAdd = false }, subtitleWarmDisabled, false},
		{"without disk", func(_ *testing.T, f *subtitleWarmFixture) {
			f.mount.cancel()
			f.mount.disk.wait(context.Background())
			f.mount.disk = nil
		}, subtitleWarmUnavailable, false},
		{"cold release", func(_ *testing.T, _ *subtitleWarmFixture) { coldRelease = func(string) bool { return true } }, subtitleWarmPolicy, false},
		{"unavailable policy", func(_ *testing.T, _ *subtitleWarmFixture) { warmPolicyUnavailable.Store(true) }, subtitleWarmPolicy, false},
		{"removed stub", func(t *testing.T, f *subtitleWarmFixture) {
			if err := os.Remove(f.path); err != nil {
				t.Fatal(err)
			}
		}, subtitleWarmReplaced, false},
		{"replaced stub", func(t *testing.T, f *subtitleWarmFixture) {
			writeStub(t, f.path, "1212121212121212121212121212121212121212", f.key.size)
		}, subtitleWarmReplaced, false},
		{"foreground read", func(_ *testing.T, f *subtitleWarmFixture) {
			f.mount.plans.active = map[subtitleFileKey]*subtitleAttempt{f.key: {}}
		}, subtitleWarmBusy, false},
		{"playback", func(t *testing.T, _ *subtitleWarmFixture) {
			app.activePumps.Store("/virtual/movie.mkv", &NativePumpState{})
			t.Cleanup(func() { app.activePumps.Delete("/virtual/movie.mkv") })
		}, subtitleWarmBusy, false},
		{"stopped worker", func(_ *testing.T, _ *subtitleWarmFixture) {}, subtitleWarmCanceled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupSubtitleWarm(t, 1<<30)
			tc.modify(t, &fx)
			fx.slot.prepare = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
				t.Fatal("ineligible file reached preparation")
				return nil, nil
			}
			if got := fx.slot.run(fx.mount, fx.key, fx.path, func() bool { return tc.stop }); got != tc.want {
				t.Errorf("outcome %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSubtitleWarmOnAddSerializesDuplicatesAndKeepsLocalMissesRetryable(t *testing.T) {
	fx := setupSubtitleWarm(t, 1<<30)
	var prepares atomic.Int64
	started, release := make(chan struct{}), make(chan struct{})
	fx.slot.prepare = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		if prepares.Add(1) == 1 {
			close(started)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return nil, nil
		}
	}
	var wg sync.WaitGroup
	results := make(chan subtitleWarmOutcome, 2)
	run := func() { results <- fx.slot.run(fx.mount, fx.key, fx.path, nil) }
	wg.Go(run)
	<-started
	var polls atomic.Int64
	wg.Go(func() {
		results <- fx.slot.run(fx.mount, fx.key, fx.path, func() bool {
			polls.Add(1)
			return false
		})
	})
	waitUntil(t, "second warmer waiting for the local preparation slot", func() bool { return polls.Load() > 1 })
	close(release)
	wg.Wait()
	a, b := <-results, <-results
	if prepares.Load() != 1 || a == b || (a != subtitleWarmReady && b != subtitleWarmReady) || (a != subtitleWarmCached && b != subtitleWarmCached) {
		t.Fatalf("duplicates got %v, %v, preparations %d", a, b, prepares.Load())
	}

	missingKey := fx.key
	missingKey.hash = "4545454545454545454545454545454545454545"
	writeStub(t, fx.path, missingKey.hash, missingKey.size)
	fx.slot.prepare = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		return nil, torr.ErrStoredPieceUnavailable
	}
	if got := fx.slot.run(fx.mount, missingKey, fx.path, nil); got != subtitleWarmLocalMiss {
		t.Fatalf("local miss = %v", got)
	}
	if _, hit, err := fx.mount.disk.lookupStored(t.Context(), missingKey); err != nil || hit {
		t.Fatalf("local miss saved a no-op plan: hit %v err %v", hit, err)
	}
}

func TestSubtitleWarmOnAddReplacementAndCancellationDuringPublishQueue(t *testing.T) {
	for _, tc := range []struct {
		name string
		want subtitleWarmOutcome
	}{
		{"replace stub", subtitleWarmReplaced},
		{"cancel attempt", subtitleWarmCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := setupSubtitleWarm(t, 1<<30)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			blocked, unblock := make(chan struct{}), make(chan struct{})
			var unblocked sync.Once
			release := func() { unblocked.Do(func() { close(unblock) }) }
			defer release()
			otherKey := fx.key
			otherKey.fileID++
			blocker := make(chan error, 1)
			fx.slot.prepare = func(ctx context.Context, _ subtitleFileKey, _ *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
				go func() {
					blocker <- fx.mount.disk.persistVerifiedIf(ctx, otherKey, nil, func(ctx context.Context) error {
						close(blocked)
						select {
						case <-ctx.Done():
							return ctx.Err()
						case <-unblock:
							return nil
						}
					})
				}()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-blocked:
					return nil, nil
				}
			}
			var stopped atomic.Bool
			done := make(chan subtitleWarmOutcome, 1)
			go func() { done <- fx.slot.run(fx.mount, fx.key, fx.path, stopped.Load) }()
			waitUntil(t, "subtitle write queued behind previous write", func() bool { return len(fx.mount.disk.jobs) == 1 })
			switch tc.want {
			case subtitleWarmReplaced:
				writeStub(t, fx.path, "3434343434343434343434343434343434343434", fx.key.size)
				release()
			case subtitleWarmCanceled:
				stopped.Store(true)
			}
			select {
			case got := <-done:
				if got != tc.want {
					t.Errorf("outcome %v, want %v", got, tc.want)
				}
			case <-ctx.Done():
				t.Fatal("queued subtitle preparation did not return")
			}
			release()
			select {
			case <-blocker:
			case <-ctx.Done():
				t.Fatal("did not release previous write")
			}
			if _, hit, err := fx.mount.disk.lookupStored(ctx, fx.key); err != nil || hit {
				t.Fatalf("rejected plan was readable: hit %v err %v", hit, err)
			}
		})
	}
}

func TestSubtitleWarmOnAddMetricLabels(t *testing.T) {
	var w promtext.Writer
	collectSubtitleWarmAdd(&w)
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	if err := promtext.Lint(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(w.Bytes(), []byte(`flodni_subtitle_warm_add_total{outcome="local_miss"}`)) {
		t.Fatal("local miss is missing from the warm-on-add metrics")
	}
}

func TestSubtitleWarmOnAddCancellationWhileWaitingForSlot(t *testing.T) {
	fx := setupSubtitleWarm(t, 1<<30)
	fx.slot.slot <- struct{}{}
	t.Cleanup(func() { <-fx.slot.slot })
	var checks atomic.Int64
	fx.slot.prepare = func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
		t.Error("canceled candidate entered the occupied slot")
		return nil, nil
	}
	done := make(chan subtitleWarmOutcome, 1)
	go func() {
		done <- fx.slot.run(fx.mount, fx.key, fx.path, func() bool {
			checks.Add(1)
			return false
		})
	}()
	waitUntil(t, "waiter cancellation poll", func() bool { return checks.Load() > 1 })
	fx.mount.cancel()
	select {
	case got := <-done:
		if got != subtitleWarmCanceled {
			t.Errorf("canceled slot waiter = %v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled waiter kept waiting for a slot")
	}
}

func TestSubtitlePlanDiskAdmissionPanicDoesNotStopWriter(t *testing.T) {
	disk, _ := openSubtitleDiskForTest(t, t.TempDir())
	key := subtitleFileKey{hash: testHash, fileID: 1, size: 128}
	if err := disk.persistVerifiedIf(t.Context(), key, nil, func(context.Context) error {
		panic("fixture")
	}); !errors.Is(err, errSubtitlePlanDiskAdmission) {
		t.Fatalf("panicking admission guard returned %v", err)
	}
	if _, hit, err := disk.lookupStored(t.Context(), key); err != nil || hit {
		t.Fatalf("panicking guard unexpectedly saved a record: hit=%v err=%v", hit, err)
	}
	if err := disk.persistVerified(t.Context(), key, nil); err != nil {
		t.Fatalf("worker stopped after admission panic: %v", err)
	}
}

func TestSubtitleWarmOnAddCacheHitDiscardsOnlyItsParkedParser(t *testing.T) {
	fx := setupSubtitleWarm(t, 1<<30)
	disk := fx.mount.disk
	if err := disk.persistVerified(t.Context(), fx.key, nil); err != nil {
		t.Fatal(err)
	}
	other := fx.key
	other.fileID++
	cache := &fx.mount.plans
	cache.mu.Lock()
	parked := newSubtitlePreparation(fx.key.size)
	cache.park(fx.key, parked)
	otherParked := newSubtitlePreparation(other.size)
	cache.park(other, otherParked)
	cache.mu.Unlock()
	if outcome := fx.slot.run(fx.mount, fx.key, fx.path, nil); outcome != subtitleWarmCached {
		t.Fatalf("cache hit via warm on add = %v", outcome)
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.parked[fx.key] != nil || cache.parked[other] == nil || parked.next != nil {
		t.Fatal("cache hit failed to discard just its own idle parser")
	}
}
