package daemon

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flodni/internal/cache"
	"flodni/internal/gostorm/torr"
	"flodni/internal/vfs"
	"flodni/internal/warmup"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// A Matroska header, an unknown-sized Segment, and separate video and subtitle tracks.
func subtitleViewFixture(t testing.TB) (data []byte, trackType int) {
	t.Helper()
	data, err := hex.DecodeString("1a45dfa38b4282886d6174726f736b6118538067ff1654ae6bab" +
		"ae91d7810173c581018381018685565f565038" +
		"ae96d7810273c58102838111868a535f544558542f415353")
	if err != nil {
		t.Fatal(err)
	}
	trackType = bytes.Index(data, []byte{0x83, 0x81, 0x11}) + 2
	return data, trackType
}

func useVerifiedSubtitleMetadata(t *testing.T, engine *fakeEngine, data []byte) {
	t.Helper()
	engine.blockFn = func(_ int, off int64, p []byte) (int, error) {
		return copy(p, data[off:]), nil
	}
	engine.blockContextFn = func(ctx context.Context, hash string, fileID int, off int64, p []byte) (int, error) {
		if !torr.RequiresVerifiedDemand(ctx) {
			t.Error("metadata request did not use verified demand")
			return 0, errors.New("unverified metadata request")
		}
		return engine.FetchBlock(hash, fileID, off, p)
	}
}

func TestEmbeddedSubtitleViewProjectsRAMReadAndPreservesOriginal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enabled  bool
		resolved bool
	}{
		{name: "disabled", resolved: true},
		{name: "unresolved", enabled: true},
		{name: "resolved", enabled: true, resolved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fe := useEngineReadPath(t)
			data, trackType := subtitleViewFixture(t)
			h := engineHandle("/test/subtitle-ram.mkv", int64(len(data)))
			useVerifiedSubtitleMetadata(t, fe, data)
			if !tc.resolved {
				h.hash = ""
			}
			if tc.enabled {
				h.subtitleView = new(subtitleView)
			}
			raCache.Put(h.path, 0, h.size-1, data)
			got := readBytes(t, h, len(data), 0)
			if tc.enabled {
				if got[trackType] == data[trackType] || !bytes.Equal(got[:trackType], data[:trackType]) {
					t.Fatalf("expected only the subtitle declaration to change, got %x", got)
				}
				// Random and overlapping reads must expose the same bytes as the first read.
				if split := readBytes(t, h, 5, int64(trackType-2)); !bytes.Equal(split, got[trackType-2:trackType+3]) {
					t.Fatalf("overlapping read = %x, got %x earlier", split, got[trackType-2:trackType+3])
				}
			} else if !bytes.Equal(got, data) {
				t.Fatal("disabled view changed the original file")
			}
			if cached := raCache.Get(h.path, 0, h.size-1); !bytes.Equal(cached, data) {
				t.Fatal("projection changed the shared RAM cache")
			}
			if (len(fe.blockCalls()) > 0) != (tc.enabled && tc.resolved) {
				t.Fatalf("unexpected metadata requests: %+v", fe.blockCalls())
			}
		})
	}
}

func TestEmbeddedSubtitleViewUsesRealContainerMagic(t *testing.T) {
	fe := useEngineReadPath(t)
	data := []byte("\x00\x00\x00\x18ftypisommp41")
	useVerifiedSubtitleMetadata(t, fe, data)
	h := engineHandle("/test/non-matroska.mkv", int64(len(data)))
	h.subtitleView = new(subtitleView)
	raCache.Put(h.path, 0, h.size-1, data)
	// Start past offset zero, as a scanner may. The raw RAM cache has the head.
	if got := readBytes(t, h, len(data)-5, 5); !bytes.Equal(got, data[5:]) {
		t.Fatalf("non-Matroska bytes changed: %x", got)
	}
	if calls := fe.blockCalls(); len(calls) != 2 || calls[0].off != 0 || calls[0].n != 4 ||
		calls[1].off != 4 || calls[1].n != 4 {
		t.Fatalf("container detection should stop after the invalid MP4 header: %+v", calls)
	}
}

func TestEmbeddedSubtitleViewDoesNotReuseAnUnresolvedResult(t *testing.T) {
	useFreshReadPath(t) // Unresolved reads have no engine to consult.
	data, trackType := subtitleViewFixture(t)
	raw := bytes.Clone(data)
	clear(raw[:4])
	h := engineHandle("/test/subtitle-unresolved.mkv", int64(len(data)))
	h.hash = ""
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	h.subtitleView = newSubtitleView(mount)
	prev := readInnerCall
	readInnerCall = func(_ *MkvHandle, _ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
		return fuse.ReadResultData(dest[:copy(dest, raw[off:])]), 0
	}
	t.Cleanup(func() { readInnerCall = prev })
	if got := readBytes(t, h, len(raw), 0); !bytes.Equal(got, raw) {
		t.Fatal("the first unresolved non-Matroska sample changed")
	}
	raw = data
	if got := readBytes(t, h, len(data), 0); got[trackType] != 0x21 {
		t.Fatalf("the second unresolved sample reused the earlier no-op: got track type 0x%x", got[trackType])
	}
}

func TestEmbeddedSubtitleViewMountKeepsItsViewAfterAConfigSave(t *testing.T) {
	newTestApp(t)
	useFreshReadPath(t)
	previousCache := metaCache
	metaCache = cache.NewLRUCache(1<<20, time.Minute)
	t.Cleanup(func() { metaCache = previousCache })
	source := t.TempDir()
	show := filepath.Join(source, "show", "season")
	if err := os.MkdirAll(show, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(show, "episode.mkv")
	data, trackType := subtitleViewFixture(t)
	meta := &vfs.Metadata{Path: path, Size: int64(len(data)), Mtime: time.Now()}
	metaCache.Put(path, meta, approximateMetadataSize(meta))
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	root := &VirtualMkvRoot{sourcePath: source, subtitleMount: mount}
	fs.NewNodeFS(root, &fs.Options{})
	ctx := context.Background()
	lookup := func(dir fs.NodeLookuper, name string) fs.InodeEmbedder {
		t.Helper()
		child, errno := dir.Lookup(ctx, name, &fuse.EntryOut{})
		if errno != 0 {
			t.Fatalf("lookup %s: %v", name, errno)
		}
		return child.Operations()
	}
	showNode := lookup(root, "show").(*VirtualDirNode)
	seasonNode := lookup(showNode, "season").(*VirtualDirNode)
	node := lookup(seasonNode, "episode.mkv").(*VirtualMkvNode)

	for i, hideInConfig := range []bool{true, false} {
		cfg := *gc()
		cfg.HideEmbeddedSubtitles = hideInConfig
		globalConfig.Store(&cfg)
		fh, flags, errno := node.Open(ctx, 0)
		if errno != 0 || flags != openFlags(i > 0) {
			t.Fatalf("open %d flags=%#x errno=%v", i, flags, errno)
		}
		h := fh.(*MkvHandle)
		h.lastGlobalUpdate = time.Now()
		h.hasSlot.Store(true)
		raCache.Put(path, 0, h.size-1, data)
		if got := readBytes(t, h, len(data), 0); got[trackType] == data[trackType] {
			t.Fatalf("open %d followed the live config rather than the mount snapshot", i)
		}
	}
}

func TestEmbeddedSubtitleViewProjectsWarmReadAndPreservesOriginal(t *testing.T) {
	fe := useEngineReadPath(t)
	hash := useDiskWarmup(t)
	data, trackType := subtitleViewFixture(t)
	useVerifiedSubtitleMetadata(t, fe, data)
	h := engineHandle("/test/subtitle-warm.mkv", int64(len(data)))
	h.hash, h.usesWarmup, h.subtitleView = hash, true, new(subtitleView)
	warmup.DiskWarmup.WriteChunk(hash, h.fileID, data, 0)
	waitUntil(t, "the raw head write", func() bool {
		return warmup.DiskWarmup.GetAvailableRange(hash, h.fileID) == int64(len(data))
	})
	// The requested byte comes from SSD, while preparation checks the engine.
	if got := readBytes(t, h, 1, int64(trackType)); got[0] == data[trackType] {
		t.Fatal("warm read exposed the embedded subtitle track type")
	}
	if len(fe.aheadCalls()) != 0 || len(fe.blockCalls()) == 0 {
		t.Fatalf("expected the warm raw read and a separate verified probe, got %v, %v", fe.aheadCalls(), fe.blockCalls())
	}
	raw := make([]byte, len(data))
	if n, err := warmup.DiskWarmup.ReadAt(hash, h.fileID, raw, 0); err != nil || n != len(data) || !bytes.Equal(raw, data) {
		t.Fatalf("raw warm head changed: read %d bytes, err %v, bytes %x", n, err, raw)
	}
}

func TestEmbeddedSubtitleViewProjectsShortReadRepair(t *testing.T) {
	fe := useEngineReadPath(t)
	data, trackType := subtitleViewFixture(t)
	useVerifiedSubtitleMetadata(t, fe, data)
	calls := fakeReadInner(t, data, trackType, len(data)-trackType)
	h := engineHandle("/test/subtitle-repaired.mkv", int64(len(data)))
	h.subtitleView = new(subtitleView)
	if got := readBytes(t, h, len(data), 0); got[trackType] == data[trackType] || *calls != 2 {
		t.Fatalf("repaired read exposed the subtitle type: type=%#x inner calls=%d", got[trackType], *calls)
	}
	if len(fe.blockCalls()) == 0 {
		t.Fatal("repaired raw read bypassed verified preparation")
	}
}

func TestEmbeddedSubtitleViewProjectsEngineReadAndPreservesOriginal(t *testing.T) {
	fe := useEngineReadPath(t)
	data, trackType := subtitleViewFixture(t)
	useVerifiedSubtitleMetadata(t, fe, data)
	fe.aheadFn = func(_ int, off int64, buf, dest []byte, onFill func(int, bool, error)) (int, error) {
		n := copy(buf, data[off:])
		onFill(n, true, nil)
		return copy(dest, buf[:n]), nil
	}
	h := engineHandle("/test/subtitle-engine.mkv", int64(len(data)))
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	h.subtitleView = newSubtitleView(mount)
	if got := readBytes(t, h, len(data), 0); got[trackType] == data[trackType] {
		t.Fatal("engine read exposed the embedded subtitle track type")
	}
	if len(fe.aheadCalls()) != 1 || len(fe.blockCalls()) == 0 {
		t.Fatalf("wanted one ordinary read with separate verified metadata, got %v, %v", fe.aheadCalls(), fe.blockCalls())
	}
	if cached := raCache.Get(h.path, 0, h.size-1); !bytes.Equal(cached, data) {
		t.Fatal("projection changed the original engine read-ahead data")
	}
}

func TestEmbeddedSubtitleViewRejectsStalePathBytesForASharedPlan(t *testing.T) {
	fe := useEngineReadPath(t)
	data, trackType := subtitleViewFixture(t)
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	useVerifiedSubtitleMetadata(t, fe, data)
	first := engineHandle("/test/replaced-stub.mkv", int64(len(data)))
	first.subtitleView = newSubtitleView(mount)
	// An unresolved handle can serve its local sample. Once resolved, neither
	// that old decision nor its path cache can seed the replacement's plan.
	stale := make([]byte, len(data))
	raCache.Put(first.path, 0, first.size-1, stale)
	first.hash = ""
	readBytes(t, first, len(stale), 0)
	if len(fe.blockCalls()) != 0 {
		t.Fatal("unresolved handle tried to verify an unknown torrent")
	}
	first.hash = testHash
	readBytes(t, first, len(stale), 0)
	fetches := len(fe.blockCalls())
	if fetches == 0 {
		t.Fatal("resolved plan was built without consulting the resolved source")
	}
	alias := engineHandle("/test/fresh-stub.mkv", int64(len(data)))
	alias.subtitleView = newSubtitleView(mount)
	raCache.Put(alias.path, 0, alias.size-1, data)
	if got := readBytes(t, alias, len(data), 0); got[trackType] == data[trackType] || len(fe.blockCalls()) != fetches {
		t.Fatal("the alias did not reuse the verified plan for its torrent file")
	}
}

func TestEmbeddedSubtitleViewUsesOnlyVerifiedMetadataAcrossRetries(t *testing.T) {
	t.Run("memory only", func(t *testing.T) { testSubtitleVerifiedRetry(t, false, 0) })
	t.Run("persistent", func(t *testing.T) { testSubtitleVerifiedRetry(t, true, 0) })
	t.Run("persistent zero padding", func(t *testing.T) { testSubtitleVerifiedRetry(t, true, 691) })
}

func testSubtitleVerifiedRetry(t *testing.T, persist bool, padding int) {
	t.Helper()
	fe := useEngineReadPath(t)
	hash := useDiskWarmup(t)
	data, trackType := subtitleViewFixture(t)
	segmentEnd := len(data)
	if padding > 0 {
		// Replace the unknown Segment size with a one-byte VINT that excludes the trailer.
		unknownSegment := []byte{0x18, 0x53, 0x80, 0x67, 0xff}
		start := bytes.Index(data, unknownSegment)
		if start < 0 {
			t.Fatal("fixture Segment does not have a one-byte unknown size")
		}
		payload := start + len(unknownSegment)
		size := segmentEnd - payload
		if size >= 0x7f {
			t.Fatalf("fixture Segment size %d does not fit in a one-byte VINT", size)
		}
		data[payload-1] = 0x80 | byte(size)
		data = append(data, make([]byte, padding)...)
	}
	stale := bytes.Clone(data)
	// The raw data can yield a false no-op, or supply an unverified zero trailer.
	clear(stale[:4])
	const path = "/test/subtitle-verified.mkv"
	newHandle := func(mount *subtitleMount) *MkvHandle {
		h := engineHandle(path, int64(len(data)))
		h.hash, h.usesWarmup = hash, true
		h.subtitleView = newSubtitleView(mount)
		return h
	}
	const fileID = 3 // engineHandle resolves the fixture to file 3
	warmup.DiskWarmup.WriteChunk(hash, fileID, stale, 0)
	waitUntil(t, "the stale SSD write", func() bool {
		return warmup.DiskWarmup.GetAvailableRange(hash, fileID) == int64(len(stale))
	})
	raCache.Put(path, 0, int64(len(data))-1, stale)

	prev := readInnerCall
	readInnerCall = func(_ *MkvHandle, _ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
		return fuse.ReadResultData(dest[:copy(dest, stale[off:])]), 0
	}
	t.Cleanup(func() { readInnerCall = prev })
	var magicReads, interruptedReads, reads int
	fe.blockContextFn = func(ctx context.Context, gotHash string, gotFileID int, off int64, p []byte) (int, error) {
		reads++
		if !torr.RequiresVerifiedDemand(ctx) || gotHash != hash || gotFileID != fileID {
			t.Error("metadata request did not use verified demand for the resolved source")
			return 0, errors.New("unverified metadata request")
		}
		if off == 0 && len(p) == 4 {
			magicReads++
		}
		interrupt := off == 0 && len(p) > 4
		if padding > 0 {
			// Withhold the final byte via the verified source while raw caches have it.
			interrupt = off+int64(len(p)) == int64(len(data))
		}
		if interrupt {
			interruptedReads++
			if interruptedReads == 1 {
				return 0, errors.New("temporarily unavailable verified metadata")
			}
		}
		return copy(p, data[off:]), nil
	}
	cacheDir := t.TempDir()
	open := func() *subtitleMount {
		mount := newSubtitleMount(true, nil)
		t.Cleanup(func() { stopSubtitleMount(mount) })
		if persist {
			mount.disk = newSubtitlePlanDisk(mount.ctx, cacheDir)
			if mount.disk == nil {
				t.Fatal("persistent subtitle cache did not start")
			}
		}
		return mount
	}
	mount := open()
	h := newHandle(mount)
	retries := subtitleMetrics.retries.Load()
	verifiedBytes := subtitleMetrics.verifiedBytes.Load()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if res, errno := h.Read(ctx, make([]byte, len(stale)), 0); res != nil || errno != syscall.EIO || magicReads != 1 || interruptedReads != 1 {
		t.Fatalf("interrupted verified plan = %v, %v, %d magic reads and %d reads of the withheld range", res, errno, magicReads, interruptedReads)
	}
	if !mount.disk.drain(ctx) {
		t.Fatal("failed preparation did not leave the persistent cache idle")
	}
	if _, hit := mount.disk.load(ctx, h.subtitleTarget()); hit {
		t.Fatal("incomplete verified preparation persisted a plan")
	}
	// A new handle resumes the verified preparation while the stale inputs remain available.
	resumed := newHandle(mount)
	if got := readBytes(t, resumed, 1, int64(trackType)); got[0] != 0x21 || magicReads != 1 || interruptedReads != 2 {
		t.Fatalf("resumed verified plan got %x, %d magic reads and %d reads of the withheld range", got, magicReads, interruptedReads)
	}
	if padding > 0 {
		// Seek to the trailer and request one extra byte to check the original EOF.
		if got := readBytes(t, resumed, padding+1, int64(segmentEnd)); !bytes.Equal(got, data[segmentEnd:]) {
			t.Fatalf("trailing read changed the %d-byte zero padding or EOF: got %d bytes", padding, len(got))
		}
	}
	if persist {
		if !mount.disk.drain(ctx) {
			t.Fatal("completed verified plan was not written")
		}
		stopSubtitleMount(mount)
		mount = open()
	}
	before := reads
	layer := subtitleMemory
	if persist {
		layer = subtitleDisk
	}
	hits := subtitleMetrics.cache[layer][subtitleCacheHit].Load()
	if got := readBytes(t, newHandle(mount), 1, int64(trackType)); got[0] != 0x21 || reads != before {
		t.Fatalf("reopened verified plan got %x and made %d metadata reads", got, reads-before)
	}
	if got := subtitleMetrics.retries.Load() - retries; got != 1 {
		t.Errorf("recorded %d resumed attempts, want one", got)
	}
	if got := subtitleMetrics.verifiedBytes.Load() - verifiedBytes; got <= 4 {
		t.Errorf("recorded only %d verified metadata bytes", got)
	}
	if got := subtitleMetrics.cache[layer][subtitleCacheHit].Load() - hits; got != 1 {
		t.Errorf("reopen recorded %d cache hits at layer %d, want one", got, layer)
	}
}

func TestEmbeddedSubtitleViewReusesAPlanOnlyForTheSameFile(t *testing.T) {
	fe := useEngineReadPath(t)
	data, trackType := subtitleViewFixture(t)
	fakeReadInner(t, data, 1)
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	mount.plans.limit = 1
	useVerifiedSubtitleMetadata(t, fe, data)
	var first *MkvHandle
	for i, path := range []string{"/test/original.mkv", "/test/another-name.mkv", "/test/original.mkv"} {
		h := engineHandle(path, int64(len(data)))
		h.subtitleView = &subtitleView{mount: mount}
		if i == 0 {
			first = h
		}
		if i == 2 {
			h.hash = "abcdef0123456789abcdef0123456789abcdef01"
		}
		before := len(fe.blockCalls())
		if got := readBytes(t, h, 1, int64(trackType)); got[0] == data[trackType] {
			t.Fatalf("open %d exposed the embedded subtitle track type", i)
		}
		if fetched := len(fe.blockCalls()) - before; (fetched == 0) != (i == 1) {
			t.Fatalf("open %d performed %d probe fetches", i, fetched)
		}
	}
	before := len(fe.blockCalls())
	if got := readBytes(t, first, 1, int64(trackType)); got[0] == data[trackType] || len(fe.blockCalls()) != before {
		t.Fatal("an open handle lost its subtitle view when its mount cache entry was evicted")
	}
}

func TestEmbeddedSubtitleViewCacheEvictsTheLeastRecentlyUsedResult(t *testing.T) {
	cache := subtitlePlanCache{limit: 2}
	ctx := t.Context()
	builds := 0
	build := func(*subtitlePreparation) subtitleBuild {
		builds++
		return subtitleBuild{outcome: &subtitleOutcome{}}
	}
	a := subtitleFileKey{hash: testHash, fileID: 1, size: 10}
	b := subtitleFileKey{hash: testHash, fileID: 2, size: 10}
	c := subtitleFileKey{hash: testHash, fileID: 1, size: 11}
	for i, key := range []subtitleFileKey{a, b, a, c, a, b} {
		before := builds
		cache.plan(ctx, nil, key, build)
		if (builds == before) != (i == 2 || i == 4) {
			t.Fatalf("lookup %d built %d plans, expected cache hit = %v", i, builds-before, i == 2 || i == 4)
		}
	}
}

func TestEmbeddedSubtitleViewRetriesProbeFailureAndHonorsCancellation(t *testing.T) {
	fe := useEngineReadPath(t)
	data, trackType := subtitleViewFixture(t)
	h := engineHandle("/test/subtitle-retry.mkv", int64(len(data)))
	h.subtitleView = new(subtitleView)
	fakeReadInner(t, data, 1)
	fe.blockFn = func(int, int64, []byte) (int, error) {
		return 0, errors.New("metadata temporarily unavailable")
	}
	if res, errno := h.Read(context.Background(), make([]byte, 1), int64(trackType)); res != nil || errno != syscall.EIO {
		t.Fatalf("transient probe failure returned raw bytes or wrong errno: %v, %v", res, errno)
	}
	ctx, cancel := context.WithCancel(context.Background())
	fe.blockContextFn = func(fetchCtx context.Context, _ string, _ int, _ int64, _ []byte) (int, error) {
		cancel()
		<-fetchCtx.Done()
		return 0, fetchCtx.Err()
	}
	if res, errno := h.Read(ctx, make([]byte, 1), int64(trackType)); res != nil || errno != syscall.EINTR {
		t.Fatalf("cancelled probe = %v, %v, want nil, EINTR", res, errno)
	}
	fe.blockContextFn = nil
	fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
		return copy(p, data[off:]), nil
	}
	if got := readBytes(t, h, 1, int64(trackType)); got[0] == data[trackType] {
		t.Fatal("the transient failures poisoned the view")
	}
	for _, call := range fe.blockCalls() {
		if call.hash != h.hash || call.fileID != h.fileID || call.n >= len(data) {
			t.Fatalf("probe read identity or byte bound is wrong: %+v", call)
		}
	}
}

// Done is evaluated just before Read waits for its peer's probe. Expose that
// point so a test can release the owner without relying on scheduling delays.
type subtitleWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *subtitleWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestEmbeddedSubtitleViewHandsOffOnlyAnOwnerCancellation(t *testing.T) {
	for _, name := range []string{"caller cancels", "force-close", "shared timeout"} {
		t.Run(name, func(t *testing.T) {
			fe := useEngineReadPath(t)
			data, trackType := subtitleViewFixture(t)
			h := engineHandle("/test/subtitle-handoff.mkv", int64(len(data)))
			other := engineHandle("/test/subtitle-alias.mkv", int64(len(data)))
			mount := newSubtitleMount(true, nil)
			t.Cleanup(mount.cancel)
			h.subtitleView = newSubtitleView(mount)
			other.subtitleView = newSubtitleView(mount)
			app.activeHandles.Store(h, true)
			prev := readInnerCall
			readInnerCall = func(_ *MkvHandle, _ context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
				return fuse.ReadResultData(dest[:copy(dest, data[off:])]), 0
			}
			t.Cleanup(func() { readInnerCall = prev })

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			ownerCtx, cancelOwner := context.WithCancel(ctx)
			waiterCtx := &subtitleWaitContext{Context: ctx, waiting: make(chan struct{})}
			var reads sync.WaitGroup
			defer func() {
				cancelOwner()
				cancel()
				reads.Wait()
			}()
			entered, timedOut := make(chan struct{}), make(chan struct{})
			var fetches atomic.Int32
			fe.blockContextFn = func(fetchCtx context.Context, _ string, _ int, off int64, p []byte) (int, error) {
				if fetches.Add(1) == 1 {
					close(entered)
					select {
					case <-fetchCtx.Done():
						return 0, fetchCtx.Err()
					case <-timedOut:
						return 0, context.DeadlineExceeded
					}
				}
				return copy(p, data[off:]), nil
			}
			type result struct {
				res   fuse.ReadResult
				errno syscall.Errno
			}
			start := func(h *MkvHandle, ctx context.Context) <-chan result {
				done := make(chan result, 1)
				reads.Go(func() {
					res, errno := h.Read(ctx, make([]byte, 1), int64(trackType))
					done <- result{res, errno}
				})
				return done
			}
			await := func(ready <-chan struct{}) {
				t.Helper()
				select {
				case <-ready:
				case <-ctx.Done():
					t.Fatal("read did not reach the shared probe")
				}
			}
			owner := start(h, ownerCtx)
			await(entered)
			waiter := start(other, waiterCtx)
			await(waiterCtx.waiting)
			if name != "shared timeout" {
				if name == "force-close" {
					forceCloseVirtualFile(h.path)
				} else {
					cancelOwner()
				}
				if got := <-owner; got.res != nil || got.errno != syscall.EINTR {
					t.Fatalf("canceled owner's read = %+v, want EINTR", got)
				}
				got := <-waiter
				if got.res == nil || got.errno != 0 {
					t.Fatalf("waiting read = %+v, want a successful replacement probe", got)
				}
				if projected, _ := got.res.Bytes(nil); len(projected) != 1 || projected[0] == data[trackType] {
					t.Fatalf("waiting read exposed the subtitle track type: %x", projected)
				}
			} else {
				close(timedOut)
				for _, done := range []<-chan result{owner, waiter} {
					if got := <-done; got.res != nil || got.errno != syscall.EIO {
						t.Fatalf("read after the shared timeout = %+v, want EIO", got)
					}
				}
				if got := fetches.Load(); got != 1 {
					t.Fatalf("shared timeout triggered %d fetches, want one", got)
				}
			}
		})
	}
}

func TestEmbeddedSubtitleViewCancelsWhileWaitingForAFetchSlot(t *testing.T) {
	fe := useEngineReadPath(t)
	h := engineHandle("/test/subtitle-slot.mkv", 100*mb)
	h.hasSlot.Store(false)
	masterDataSemaphore = make(chan struct{}, 1)
	masterDataSemaphore <- struct{}{}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	waitCtx := &subtitleWaitContext{Context: ctx, waiting: make(chan struct{})}
	probe := subtitleProbe{ctx: waitCtx, h: h, hash: h.hash, fileID: h.fileID}
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err = probe.ReadAt(make([]byte, 4), 0)
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-waitCtx.waiting:
	case <-ctx.Done():
		t.Fatal("probe did not reach the fetch slot wait")
	}
	cancel()
	<-done
	if !errors.Is(err, context.Canceled) || len(fe.blockCalls()) != 0 || len(masterDataSemaphore) != 1 {
		t.Fatalf("canceled slot wait = %v, %d fetches, %d held slots", err, len(fe.blockCalls()), len(masterDataSemaphore))
	}
}

func TestEmbeddedSubtitleViewUsesItsOnlyPumpSlot(t *testing.T) {
	fe := useEngineReadPath(t)
	h := engineHandle("/test/subtitle-own-slot.mkv", 100*mb)
	masterDataSemaphore = make(chan struct{}, 1)
	masterDataSemaphore <- struct{}{} // the pump already holds the only slot
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	probe := subtitleProbe{ctx: ctx, h: h, hash: h.hash, fileID: h.fileID}
	if n, err := probe.ReadAt(make([]byte, 4), 0); n != 4 || err != nil {
		t.Fatalf("pump handle probe = %d, %v", n, err)
	}
	if len(masterDataSemaphore) != 1 || len(fe.blockCalls()) != 1 {
		t.Fatalf("probe left %d slots and made %d fetches", len(masterDataSemaphore), len(fe.blockCalls()))
	}
}

func TestEmbeddedSubtitleViewStopsAnActiveProbeWithTheMount(t *testing.T) {
	fe := useEngineReadPath(t)
	data, trackType := subtitleViewFixture(t)
	fakeReadInner(t, data, 1)
	stop := make(chan struct{})
	mount := newSubtitleMount(true, stop)
	t.Cleanup(mount.cancel)
	h := engineHandle("/test/subtitle-mount-stop.mkv", int64(len(data)))
	h.subtitleView = &subtitleView{mount: mount}
	entered := make(chan struct{})
	fe.blockContextFn = func(ctx context.Context, _ string, _ int, _ int64, _ []byte) (int, error) {
		close(entered)
		<-ctx.Done()
		return 0, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	var errno syscall.Errno
	go func() {
		defer close(done)
		_, errno = h.Read(ctx, make([]byte, 1), int64(trackType))
	}()
	defer func() {
		cancel()
		<-done
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("probe did not enter the engine")
	}
	close(stop)
	<-done
	if errno != syscall.EINTR || ctx.Err() != nil {
		t.Fatalf("mount stop = %v, caller context = %v, want EINTR with a live caller", errno, ctx.Err())
	}
}

func TestEmbeddedSubtitleViewProbeUsesTheReaderBudget(t *testing.T) {
	fe := useEngineReadPath(t)
	const firstFetch = 200 * mb
	s, _ := refuseEnv(t, 4)
	h := engineHandle(s.path, s.size)
	probe := subtitleProbe{ctx: t.Context(), h: h, hash: h.hash, fileID: h.fileID}
	if n, err := probe.ReadAt(make([]byte, 4), firstFetch); err != nil || n != 4 {
		t.Fatalf("probe at fresh budget = %d, %v", n, err)
	}
	if got := s.unconfirmedSwarm.Load(); got != 4 {
		t.Fatalf("metadata fetch charged %d bytes to the reader, want 4", got)
	}
	unconfirmedReadHold, unconfirmedHoldPoll = time.Millisecond, time.Millisecond
	if got := h.budgetGate(t.Context(), firstFetch+4, 4); got != errnoBudgetRefused {
		t.Fatalf("ordinary read after its budget hold = %v, want refusal", got)
	}
	if n, err := probe.ReadAt(make([]byte, 4), firstFetch+4); err == nil || n != 0 || len(fe.blockCalls()) != 1 {
		t.Fatalf("probe after the budget refusal = %d, %v, %d fetches", n, err, len(fe.blockCalls()))
	}
}

func TestEmbeddedSubtitleViewProbeWaitsForLatePlaybackConfirmation(t *testing.T) {
	fe := useEngineReadPath(t)
	s, _ := refuseEnv(t, 4)
	s.unconfirmedSwarm.Store(4)
	h := engineHandle(s.path, s.size)
	unconfirmedReadHold = 5 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	probe := subtitleProbe{ctx: ctx, h: h, hash: h.hash, fileID: h.fileID}
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := probe.ReadAt(make([]byte, 4), 200*mb)
		result <- err
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitUntil(t, "the metadata probe waiting for a play webhook", h.budgetHold.held.Load)
	if len(fe.blockCalls()) != 0 {
		t.Fatal("a fetch started during the reader budget hold")
	}
	confirmPlayback(s.path)
	noteConfirmedLate(s.path)
	if err := <-result; err != nil || len(fe.blockCalls()) != 1 || app.unconfirmedHolds[rbHoldLifted].Load() != 1 {
		t.Fatalf("late confirmation returned %v, made %d fetches, lifted %d holds", err, len(fe.blockCalls()), app.unconfirmedHolds[rbHoldLifted].Load())
	}
}

func TestEmbeddedSubtitleViewWakesOnlyWhenThePlanIsMissing(t *testing.T) {
	fe := useEngineReadPath(t)
	data, _ := subtitleViewFixture(t)
	useVerifiedSubtitleMetadata(t, fe, data)
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	h := engineHandle("/test/subtitle-warm-wake.mkv", int64(len(data)))
	h.subtitleView = newSubtitleView(mount)
	h.magnet = "magnet:?xt=urn:btih:" + h.hash
	prevLive := torrentLive
	t.Cleanup(func() { torrentLive = prevLive })
	woke := 0
	live := false
	torrentLive = func(string) bool { return live }
	h.wake = func(ctx context.Context, magnet string, index int) error {
		if ctx.Err() != nil || magnet != h.magnet || index != h.fileID {
			t.Fatalf("invalid wake context or target for file %d", index)
		}
		woke++
		live = true
		return nil
	}
	first, err := h.subtitleView.plan(t.Context(), h, data, 0)
	if first == nil || err != nil || woke != 1 || len(fe.blockCalls()) == 0 {
		t.Fatalf("metadata miss = %v, %v, wake calls = %d, fetches = %d", first, err, woke, len(fe.blockCalls()))
	}
	live = false // A cached projection can be used after the source goes idle.
	before := len(fe.blockCalls())
	h.subtitleView = newSubtitleView(mount)
	if p, err := h.subtitleView.plan(t.Context(), h, nil, 0); p != first || err != nil || woke != 1 || len(fe.blockCalls()) != before {
		t.Fatalf("cached plan = %v, %v, wake calls = %d, fetches = %d", p, err, woke, len(fe.blockCalls())-before)
	}
}

func TestEmbeddedSubtitleViewFailsOnAmbiguousEBML(t *testing.T) {
	fe := useEngineReadPath(t)
	data := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0, 0}
	useVerifiedSubtitleMetadata(t, fe, data)
	h := engineHandle("/test/ambiguous-ebml.mkv", int64(len(data)))
	h.subtitleView = new(subtitleView)
	raCache.Put(h.path, 0, h.size-1, data)
	if res, errno := h.Read(context.Background(), make([]byte, len(data)), 0); res != nil || errno != syscall.EIO {
		t.Fatalf("ambiguous EBML returned raw bytes or wrong errno: %v, %v", res, errno)
	}
	if len(fe.blockCalls()) == 0 {
		t.Fatal("ambiguous EBML never reached the parser")
	}
}

func TestEmbeddedSubtitleViewPanelSavesBothToggleValues(t *testing.T) {
	for _, want := range []string{
		`type="checkbox" name="hide_embedded_subtitles"`,
		`input.checked = originalEngine[k] === true`,
		`data[k] = formData.has(k)`,
		`restart Flodni`,
	} {
		if !strings.Contains(string(settingsHTML), want) {
			t.Errorf("the panel lacks %q", want)
		}
	}
}
