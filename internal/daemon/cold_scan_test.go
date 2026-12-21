package daemon

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/vfs"
	"flodni/internal/warmup"
)

type coldScanEngine struct {
	*fakeEngine
	live   atomic.Bool
	demand atomic.Int32
}

func (e *coldScanEngine) FetchDemand(ctx context.Context, hash string, fileID int, size, off int64, p []byte) (int, error) {
	e.demand.Add(1)
	return e.fakeEngine.FetchDemand(ctx, hash, fileID, size, off, p)
}

func (e *coldScanEngine) Wake(ctx context.Context, magnet string, idx int) error {
	if err := e.fakeEngine.Wake(ctx, magnet, idx); err != nil {
		return err
	}
	e.live.Store(true)
	return nil
}

func useColdScan(t *testing.T, enabled bool, fileID int) (*VirtualMkvNode, *coldScanEngine) {
	t.Helper()
	engine := &coldScanEngine{fakeEngine: useEngineReadPath(t)}
	nativeBridge = engine
	prevPolicy, prevLive := coldRelease, torrentLive
	coldRelease = func(hash string) bool { return enabled && hash == testHash }
	torrentLive = func(string) bool { return engine.live.Load() }
	t.Cleanup(func() { coldRelease, torrentLive = prevPolicy, prevLive })
	cfg := *gc()
	cfg.PumpOnOpen = true
	globalConfig.Store(&cfg)
	path := filepath.Join(t.TempDir(), library.EpisodeFilename("Example Show", 1, 5228, testHash[:8]))
	url := fmt.Sprintf("http://x/stream?link=%s&index=%d", testHash, fileID)
	const size = 300 * mb
	if err := os.WriteFile(path, fmt.Appendf(nil, "%s\n%d\n", url, size), 0600); err != nil {
		t.Fatal(err)
	}
	stub, err := vfs.ReadMetadataFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	node := &VirtualMkvNode{vMeta: &vfs.Metadata{URL: stub.URL, Path: path, Size: size, Mtime: stub.Mtime}}
	useEngineFiles(t, []library.TorrentFile{
		{Index: 1, Path: "a.mkv", Length: 100 * mb},
		{Index: 2, Path: "b.mkv", Length: size},
	})
	return node, engine
}

func openColdScan(t *testing.T, node *VirtualMkvNode) *MkvHandle {
	t.Helper()
	fh, _, errno := node.Open(context.Background(), 0)
	if errno != 0 {
		t.Fatalf("Open = %v", errno)
	}
	h := fh.(*MkvHandle)
	t.Cleanup(func() {
		if v, ok := app.activePumps.Load(h.path); ok {
			v.(*NativePumpState).cancel()
			waitUntil(t, "pump to release its slot", func() bool { return !h.hasSlot.Load() })
		}
		_ = h.Release(context.Background())
		if val, ok := app.priorityTimers.LoadAndDelete(h.path); ok {
			val.(interface{ Stop() bool }).Stop()
		}
		tailFillTargets.Delete(h.path)
		forgetPathFiles(h.path)
	})
	return h
}

func readColdScan(t *testing.T, h *MkvHandle, off int64, size int) {
	t.Helper()
	dest := make([]byte, size)
	res, errno := h.Read(context.Background(), dest, off)
	if errno != 0 || res == nil || res.Size() != size || !bytes.Equal(dest, wantPattern(size, off)) {
		t.Fatalf("Read(off=%d, size=%d) = %v, %v, or wrong bytes", off, size, res, errno)
	}
}

func TestColdScanReopenKeepsLatestOpenedAt(t *testing.T) {
	node, _ := useColdScan(t, true, 2)
	h := openColdScan(t, node)
	v, _ := app.playbackRegistry.Load(h.path)
	prior := v.(*PlaybackState)
	// Model another Open with a later start time winning the lock first.
	later := time.Now().Add(time.Minute)
	prior.mu.Lock()
	prior.OpenedAt, prior.IsStopped = later, true
	prior.mu.Unlock()

	openColdScan(t, node)
	if current, _ := app.playbackRegistry.Load(h.path); current != prior {
		t.Fatal("same cold stub replaced the playback state")
	}
	prior.mu.RLock()
	defer prior.mu.RUnlock()
	if !prior.OpenedAt.Equal(later) {
		t.Fatal("earlier cold open moved the latest open time backwards")
	}
	if prior.IsStopped {
		t.Fatal("cold reopen did not clear the stop flag")
	}
}

func TestColdScanOpenOnlyDoesNotResolveOrWake(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	lookups := 0
	engineFileList = func(string) []library.TorrentFile { lookups++; return nil }
	lookupStoredFiles = func(string) ([]library.TorrentFile, error) { lookups++; return nil, nil }
	h := openColdScan(t, node)
	if _, errno := h.Read(context.Background(), nil, 0); errno != 0 {
		t.Fatalf("empty read = %v", errno)
	}
	if _, errno := h.Read(context.Background(), make([]byte, 4096), h.size); errno != 0 {
		t.Fatalf("EOF read = %v", errno)
	}
	_ = h.Release(context.Background())
	if lookups != 0 || engine.wakeCount() != 0 || engine.readerCount() != 0 || len(engine.aheadCalls()) != 0 || len(engine.blockCalls()) != 0 {
		t.Fatalf("open-only handle touched engine: lists=%d wakes=%d readers=%d ahead=%v blocks=%v", lookups, engine.wakeCount(), engine.readerCount(), engine.aheadCalls(), engine.blockCalls())
	}
}

func TestColdScanDemandReadsOnlyRequestedBytesAtResolvedID(t *testing.T) {
	node, engine := useColdScan(t, true, 1) // stale index 1 must resolve to file 2
	h := openColdScan(t, node)
	const request = 256 * 1024
	offsets := []int64{0, 40*mb - request, 250 * mb, h.size - request}
	for _, off := range offsets {
		readColdScan(t, h, off, request)
	}
	if got := engine.aheadCalls(); len(got) != 0 {
		t.Fatalf("cold scan started read-ahead: %+v", got)
	}
	if got := engine.demand.Load(); int(got) != len(offsets) {
		t.Fatalf("exact demand calls = %d, want %d", got, len(offsets))
	}
	if got := engine.blockCalls(); len(got) != len(offsets) {
		t.Fatalf("demand calls = %+v, want one per read", got)
	} else {
		for i, off := range offsets {
			if got[i] != (blockCall{hash: testHash, fileID: 2, off: off, n: request}) {
				t.Errorf("demand request %d = %+v", i, got[i])
			}
		}
	}
	if engine.wakeCount() != 1 || engine.readerCount() != 0 {
		t.Fatalf("wakes=%d readers=%d, want one first-read wake and no pump", engine.wakeCount(), engine.readerCount())
	}
}

func TestColdScanRemovedBeforeFirstReadNeverWakes(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	h := openColdScan(t, node)
	if err := os.Remove(node.vMeta.Path); err != nil {
		t.Fatal(err)
	}
	_, errno := h.Read(context.Background(), make([]byte, 4096), 0)
	if errno == 0 || engine.wakeCount() != 0 || len(engine.aheadCalls()) != 0 || len(engine.blockCalls()) != 0 {
		t.Fatalf("removed first read = %v, wakes=%d ahead=%v blocks=%v", errno, engine.wakeCount(), engine.aheadCalls(), engine.blockCalls())
	}
}

func TestColdScanWakeRefusedWithoutFetching(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	engine.wakeFn = func(context.Context, string, int) error { return native.ErrNotStored }
	h := openColdScan(t, node)
	for range 2 {
		if _, errno := h.Read(context.Background(), make([]byte, 4096), 0); errno != syscall.EIO {
			t.Fatalf("refused Read = %v, want EIO", errno)
		}
	}
	if engine.wakeCount() != 1 || len(engine.aheadCalls()) != 0 || len(engine.blockCalls()) != 0 || engine.readerCount() != 0 {
		t.Fatalf("refused wakes=%d reads=%d ahead=%v blocks=%v", engine.wakeCount(), engine.readerCount(), engine.aheadCalls(), engine.blockCalls())
	}
}

func TestColdScanLongEpisodeMarkSelectsOnlyTheExactEpisode(t *testing.T) {
	choose := playedKeys{section: "show", seriesTitle: "Example Show", season: optInt{v: 1, ok: true}, episode: optInt{v: 5228, ok: true}}
	matching := playedCandidate{path: "/media/Example.Show.S01E5228.mkv", key: warmup.FileKey{Hash: testHash, FileIdx: 2}}
	sibling := playedCandidate{path: "/media/Example.Show.S01E5229.mkv", key: warmup.FileKey{Hash: testHash, FileIdx: 3}}
	pick, ok := choosePlayedFile(choose, []playedCandidate{sibling, matching})
	if !ok || pick.key != matching.key {
		t.Fatalf("series metadata picked %+v, want %+v", pick, matching)
	}
}

func TestColdScanDoesNotReuseAnotherTargetsRAMBytes(t *testing.T) {
	node, engine := useColdScan(t, true, 1)
	h := openColdScan(t, node)
	const request = 256 * 1024
	tailFillTargets.Store(h.path, tailFillTarget{hash: testHash, fileID: 1, size: 100 * mb})
	raCache.Put(h.path, 0, request-1, bytes.Repeat([]byte{0xff}, request))
	readColdScan(t, h, 0, request)
	if call := engine.blockCalls(); len(call) != 1 || call[0].fileID != 2 {
		t.Fatalf("read served from the wrong target: %+v", call)
	}
}

func TestColdScanFirstReadUsesAValidSSDHeadWithoutWaking(t *testing.T) {
	node, engine := useColdScan(t, true, 1)
	hash := useDiskWarmup(t)
	historical := coldRelease
	coldRelease = func(h string) bool { return h == hash }
	t.Cleanup(func() { coldRelease = historical })
	node.vMeta.URL = fmt.Sprintf("http://x/stream?link=%s&index=1", hash)
	if err := os.WriteFile(node.vMeta.Path, fmt.Appendf(nil, "%s\n%d\n", node.vMeta.URL, node.vMeta.Size), 0600); err != nil {
		t.Fatal(err)
	}
	writeHead(t, hash, 2, int(mb))
	h := openColdScan(t, node)
	readColdScan(t, h, 0, 4096)
	if engine.wakeCount() != 0 || engine.readerCount() != 0 || len(engine.blockCalls()) != 0 || len(engine.aheadCalls()) != 0 {
		t.Fatal("SSD head read reached the engine")
	}
}

func TestColdScanCancellationAllowsTheNextReadToResolve(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	// Model an older stored record with no saved file list. Its first read has to
	// wait for the stored wake before the resident list is available.
	engineFileList = func(string) []library.TorrentFile {
		if !engine.live.Load() {
			return nil
		}
		return []library.TorrentFile{{Index: 2, Path: "episode.mkv", Length: node.vMeta.Size}}
	}
	started := make(chan struct{})
	var attempts atomic.Int32
	engine.wakeFn = func(ctx context.Context, _ string, _ int) error {
		if attempts.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}
		return nil
	}
	h := openColdScan(t, node)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first, second := make(chan syscall.Errno, 1), make(chan syscall.Errno, 1)
	go func() {
		_, errno := h.Read(ctx, make([]byte, 4096), 0)
		first <- errno
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("wake did not start")
	}
	go func() {
		_, errno := h.Read(context.Background(), make([]byte, 4096), 4096)
		second <- errno
	}()
	cancel()
	if errno := <-first; errno != syscall.EINTR {
		t.Fatalf("cancelled Read = %v, want EINTR", errno)
	}
	if errno := <-second; errno != 0 {
		t.Fatalf("waiting Read = %v, want success", errno)
	}
	if got := engine.blockCalls(); len(got) != 1 || got[0].off != 4096 || engine.wakeCount() != 2 {
		t.Fatalf("after cancelling a resolver: blocks=%+v wakes=%d", got, engine.wakeCount())
	}
}

func TestColdScanReleaseCancelsTheFirstWake(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	started := make(chan struct{})
	engine.wakeFn = func(ctx context.Context, _ string, _ int) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	h := openColdScan(t, node)
	read := make(chan syscall.Errno, 1)
	go func() {
		_, errno := h.Read(context.Background(), make([]byte, 4096), 0)
		read <- errno
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("wake did not start")
	}
	_ = h.Release(context.Background())
	select {
	case errno := <-read:
		if errno != syscall.EINTR {
			t.Fatalf("released Read = %v, want EINTR", errno)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("released Read kept waiting for its wake")
	}
	if engine.readerCount() != 0 || len(engine.blockCalls()) != 0 || len(engine.aheadCalls()) != 0 {
		t.Fatal("release let its read start engine data work")
	}
}

func TestColdScanExactEpisodePlayBeforeReadPromotesAndProtects(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	h := openColdScan(t, node)

	siblingMeta := *node.vMeta
	siblingMeta.Path = filepath.Join(filepath.Dir(h.path), library.EpisodeFilename("Example Show", 1, 5229, testHash[:8]))
	siblingMeta.URL = fmt.Sprintf("http://x/stream?link=%s&index=3", testHash)
	if err := os.WriteFile(siblingMeta.Path, fmt.Appendf(nil, "%s\n%d\n", siblingMeta.URL, siblingMeta.Size), 0600); err != nil {
		t.Fatal(err)
	}
	sibling := openColdScan(t, &VirtualMkvNode{vMeta: &siblingMeta})
	useEngineFiles(t, []library.TorrentFile{
		{Index: 2, Path: "first.mkv", Length: h.size},
		{Index: 3, Path: "second.mkv", Length: h.size},
	})
	oldStates := fileStates
	fileStates = newFileStateIndex(nil, 90)
	t.Cleanup(func() { fileStates = oldStates })

	postWebhook(t, `{"event":"media.play","Metadata":{"grandparentTitle":"Example Show","librarySectionType":"show","parentIndex":1,"index":5228}}`)
	if !playbackConfirmed(h.path) || playbackConfirmed(sibling.path) {
		t.Fatalf("metadata-only webhook confirmed (target=%v sibling=%v)", playbackConfirmed(h.path), playbackConfirmed(sibling.path))
	}
	if !fileStates.IsPlayed(warmup.FileKey{Hash: testHash, FileIdx: 2}) || fileStates.IsPlayed(warmup.FileKey{Hash: testHash, FileIdx: 3}) {
		t.Fatal("played mark did not protect exactly the episode")
	}
	if engine.wakeCount() != 0 || engine.readerCount() != 0 {
		t.Fatal("webhook without a data read started the engine")
	}
	readColdScan(t, h, 0, 256*1024)
	if engine.wakeCount() != 1 || engine.readerCount() != 1 {
		t.Fatalf("confirmed data read wakes=%d, readers=%d", engine.wakeCount(), engine.readerCount())
	}
}

func TestColdScanContiguousStreamingPromotesWithoutWebhook(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	h := openColdScan(t, node)
	for i := int64(0); i <= int64(primaryProofReads); i++ {
		readColdScan(t, h, i*mb, int(mb))
	}
	if got := len(engine.blockCalls()); got != primaryProofReads+1 || engine.readerCount() != 0 {
		t.Fatalf("reads before proof = %d demand and %d pump readers", got, engine.readerCount())
	}
	readColdScan(t, h, (int64(primaryProofReads)+1)*mb, int(mb))
	if engine.readerCount() != 1 || playbackConfirmed(h.path) {
		t.Fatal("sequential data did not promote to playback without confirmation")
	}
	v, _ := app.playbackRegistry.Load(h.path)
	ps := v.(*PlaybackState)
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	if ps.LastSeekOff != 0 {
		t.Errorf("inference changed the persisted resume offset: %d", ps.LastSeekOff)
	}
}

func TestColdScanPolicyDoesNotChangeNormalPumpOnOpen(t *testing.T) {
	node, engine := useColdScan(t, false, 2)
	openColdScan(t, node)
	if engine.wakeCount() != 1 || engine.readerCount() != 1 {
		t.Fatalf("normal open wakes=%d, readers=%d, want one of each", engine.wakeCount(), engine.readerCount())
	}
}

func TestColdScanOpenOnlyDoesNotPersistOrPauseWarmers(t *testing.T) {
	node, _ := useColdScan(t, true, 2)
	h := openColdScan(t, node)
	db := testStore(t, filepath.Join(t.TempDir(), "playback.db"))
	previous := stateDB
	stateDB = db
	t.Cleanup(func() { stateDB = previous })

	val, _ := app.playbackRegistry.Load(h.path)
	ps := val.(*PlaybackState)
	savePlaybackStateToDB(ps) // periodic cleanup's persistence call
	recent, err := db.LoadPlaybackStates(time.Hour)
	if err != nil || len(recent) != 0 {
		t.Errorf("open-only cold path persisted %+v, err=%v", recent, err)
	}

	ps.SetHealthy(true)
	if computePlaybackOpen() {
		t.Error("confirmation on an open-only cold handle paused warming")
	}
	recent, err = db.LoadPlaybackStates(time.Hour)
	if err != nil || len(recent) != 1 || !recent[0].IsHealthy {
		t.Fatalf("confirmed playback persisted %+v, err=%v", recent, err)
	}
	readColdScan(t, h, 0, 256*1024)
	if !computePlaybackOpen() {
		t.Error("confirmed data reader did not pause warming")
	}
	ps.SetHealthy(false)
	recent, err = db.LoadPlaybackStates(time.Hour)
	if err != nil || len(recent) != 1 || recent[0].IsHealthy {
		t.Fatalf("stopped playback persisted %+v, err=%v", recent, err)
	}
}

func TestColdScanLinkedPlayedMarkResolvesTheSelectedStub(t *testing.T) {
	node, engine := useColdScan(t, true, 1)
	h := openColdScan(t, node)
	v, _ := app.playbackRegistry.Load(h.path)
	stub := v.(*PlaybackState).coldIdentity()
	keys := playedKeys{
		section: "show", seriesTitle: "Example Show",
		season: optInt{v: 1, ok: true}, episode: optInt{v: 5228, ok: true},
		linked: linkedSnap{l: &linkedIndex{}, set: stubSet{filepath.Base(h.path): {}}},
	}
	chosen, ok := choosePlayedFile(keys, []playedCandidate{
		{path: "/another/Example.Show.S01E5228.mkv", key: warmup.FileKey{Hash: testHash, FileIdx: 1}},
		{path: h.path, cold: stub},
	})
	if !ok || chosen.key != (warmup.FileKey{Hash: testHash, FileIdx: 2}) || engine.wakeCount() != 0 {
		t.Fatalf("linked played mark chose %+v, ok=%t, wakes=%d", chosen.key, ok, engine.wakeCount())
	}
}

func TestColdScanSubtitleMetadataProbeAlsoUsesExactDemand(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	h := openColdScan(t, node)
	var verified []bool
	engine.blockContextFn = func(ctx context.Context, _ string, _ int, off int64, p []byte) (int, error) {
		verified = append(verified, torr.RequiresVerifiedDemand(ctx))
		return copy(p, wantPattern(len(p), off)), nil
	}
	readColdScan(t, h, 0, 4096)
	probe := subtitleProbe{ctx: context.Background(), h: h, hash: testHash, fileID: 2}
	buf := make([]byte, 32)
	n, err := probe.ReadAt(buf, 1*mb)
	if err != nil || n != 32 || !bytes.Equal(buf, wantPattern(32, 1*mb)) || engine.demand.Load() != 2 {
		t.Fatalf("subtitle probe read %d err=%v exact demands=%d", n, err, engine.demand.Load())
	}
	if len(verified) != 2 || verified[0] || !verified[1] {
		t.Fatalf("cold raw and metadata verification marker = %v, want [false true]", verified)
	}
}

func TestColdScanDemandMissDoesNotQueueWarmupWrites(t *testing.T) {
	node, _ := useColdScan(t, true, 2)
	useDiskWarmup(t)
	var verifies atomic.Int32
	prev := warmup.RangeVerified
	warmup.RangeVerified = func(string, int, int64, int64) bool {
		verifies.Add(1)
		return true
	}
	t.Cleanup(func() { warmup.RangeVerified = prev })
	h := openColdScan(t, node)
	readColdScan(t, h, 0, 4096)
	readColdScan(t, h, h.size-4096, 4096)
	if got := verifies.Load(); got != 0 {
		t.Errorf("cold scan queued %d warmup verification calls", got)
	}
}

func TestColdScanPastPlaybackDoesNotPromoteANewProbe(t *testing.T) {
	for _, historical := range []string{"resume offset", "inferred stream"} {
		t.Run(historical, func(t *testing.T) {
			node, engine := useColdScan(t, true, 2)
			ps := &PlaybackState{Path: node.vMeta.Path, Hash: testHash}
			app.playbackRegistry.Store(node.vMeta.Path, ps)
			if historical == "resume offset" {
				ps.LastSeekOff, ps.ReadCount, ps.LastReadAt = 80*mb, 10, time.Now()
			} else {
				player := openColdScan(t, node)
				for i := int64(0); i <= int64(primaryProofReads); i++ {
					readColdScan(t, player, i*mb, int(mb))
				}
				if !ps.IsInferredPlayback() {
					t.Fatal("the first handle did not prove playback")
				}
				_ = player.Release(context.Background())
			}
			demands := engine.demand.Load()
			h := openColdScan(t, node)
			readColdScan(t, h, 12*mb, 4096)
			if engine.readerCount() != 0 || engine.demand.Load()-demands != 1 || computePlaybackOpen() {
				t.Fatalf("new probe became playback: pumps=%d exact reads=%d warm pause=%t",
					engine.readerCount(), engine.demand.Load()-demands, computePlaybackOpen())
			}
		})
	}
}

func TestColdScanFirstReadUsesResidentLengthOrFallsBack(t *testing.T) {
	for _, tc := range []struct {
		name          string
		fileID        int
		cachedLength  int64
		resident      bool
		wantFullLists int
	}{
		{name: "current resident index", fileID: 2, cachedLength: 300 * mb, resident: true},
		{name: "stale resident index", fileID: 1, cachedLength: 100 * mb, resident: true, wantFullLists: 1},
		{name: "stored only", fileID: 1, wantFullLists: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, engine := useColdScan(t, true, tc.fileID)
			engine.live.Store(tc.resident)
			prior := residentColdFileLength
			t.Cleanup(func() { residentColdFileLength = prior })
			residentColdFileLength = func(hash string, index int) (int64, bool) {
				if hash != testHash || index != tc.fileID {
					t.Fatalf("length lookup for (%s, %d)", hash, index)
				}
				return tc.cachedLength, tc.resident
			}
			files := []library.TorrentFile{
				{Index: 1, Path: "first.mkv", Length: 100 * mb},
				{Index: 2, Path: "second.mkv", Length: 300 * mb},
			}
			fullLists := 0
			engineFileList = func(string) []library.TorrentFile {
				fullLists++
				if tc.resident {
					return files
				}
				return nil
			}
			lookupStoredFiles = func(string) ([]library.TorrentFile, error) {
				fullLists++
				return files, nil
			}

			h := openColdScan(t, node)
			readColdScan(t, h, 0, 4096)
			if calls := engine.blockCalls(); len(calls) != 1 || calls[0].fileID != 2 {
				t.Fatalf("demand = %+v, want the verified index 2", calls)
			}
			if fullLists != tc.wantFullLists {
				t.Fatalf("full list lookups = %d, want %d", fullLists, tc.wantFullLists)
			}
		})
	}
}

func TestColdScanRejectsSymlinkSwapBeforeFirstRead(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	h := openColdScan(t, node)
	store := filepath.Join(t.TempDir(), "existing.mkv")
	if err := os.Rename(h.path, store); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(store, h.path); err != nil {
		t.Fatal(err)
	}
	_, errno := h.Read(context.Background(), make([]byte, 4096), 0)
	if errno != syscall.EIO || engine.wakeCount() != 0 || engine.demand.Load() != 0 {
		t.Fatalf("read after symlink swap = %v, wakes=%d demands=%d", errno, engine.wakeCount(), engine.demand.Load())
	}
}

func TestStoredWakeColdLookupRecovery(t *testing.T) {
	node, engine := useColdScan(t, true, 2)
	engineFileList = func(string) []library.TorrentFile { return nil }
	h := openColdScan(t, node)
	lookups := 0
	lookupStoredFiles = func(string) ([]library.TorrentFile, error) {
		lookups++
		if lookups == 1 {
			return nil, native.ErrStoreUnavailable
		}
		return []library.TorrentFile{{Index: 2, Length: h.size}}, nil
	}
	if _, errno := h.Read(t.Context(), make([]byte, 4096), 0); errno != syscall.EIO || engine.wakeCount() != 0 || lookups != 1 || h.wakeRefused.Load() {
		t.Fatal("cold lookup retried, woke or latched")
	}
	readColdScan(t, h, 0, 4096)
	if engine.wakeCount() != 1 || lookups != 2 {
		t.Fatal("cold read did not recover")
	}
}

func TestStoredWakeWarmHeadLookupFailure(t *testing.T) {
	node, engine := useColdScan(t, false, 2)
	hash := useDiskWarmup(t)
	node.vMeta.URL = "http://x/stream?link=" + hash + "&index=2"
	writeHead(t, hash, 2, int(mb))
	engineFileList = func(string) []library.TorrentFile { return nil }
	lookups := 0
	lookupStoredFiles = func(string) ([]library.TorrentFile, error) { lookups++; return nil, native.ErrStoreUnavailable }
	if fh, _, errno := node.Open(t.Context(), 0); fh != nil || errno != syscall.EIO || lookups != 1 || engine.wakeCount() != 0 {
		t.Fatalf("warm head lookup: errno=%v, lookups=%d, wakes=%d", errno, lookups, engine.wakeCount())
	}
}
