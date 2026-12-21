package daemon

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/warmup"
)

const ramAt = 128 * mb
const ramOther = "abcdef0123456789abcdef0123456789abcdef01"

func ramHandle(t *testing.T, path, hash string) *MkvHandle {
	t.Helper()
	return ramFileHandle(t, path, hash, 3)
}

func ramFileHandle(t *testing.T, path, hash string, index int) *MkvHandle {
	t.Helper()
	h := engineHandle(path, gb)
	h.hash, h.fileID = hash, index
	h.openID = plexHandleSeq.Add(1)
	h.ram = raCache.OpenSource(path, hash, h.fileID, h.size)
	if !rememberOpenTarget(h.ram, h.path, h.hash, h.fileID, h.size, false) {
		t.Fatal("target not registered")
	}
	storeOpenHandle(h)
	t.Cleanup(func() { h.ram.Release(); app.activeHandles.Delete(h); tailFillTargets.Delete(path) })
	return h
}

// Two different torrents have the same size and mount path. The old
// engine read finishes only after the new source has taken the path.
func TestRAMLateWriters(t *testing.T) {
	for _, kind := range []string{"resume", "seek", "demand", "pump", "predict"} {
		for _, seed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/replacement=%t", kind, seed), func(t *testing.T) {
				fe := useEngineReadPath(t)
				source := loanPrefetch
				if kind == "demand" {
					source = loanDemand
				} else if kind == "pump" {
					source = loanPump
				}
				before := fetchMetrics.discarded[source].Load()
				h := ramHandle(t, "/test/replaced.mkv", testHash)
				replace := func() {
					if got := fetchMetrics.buffers[source].Load(); got != 8*mb {
						t.Errorf("%s holds %d bytes, want full loan", kind, got)
					}
					ramHandle(t, h.path, ramOther)
					if seed {
						raCache.Put(h.path, ramAt, ramAt, []byte{'B'})
					}
				}
				switch kind {
				case "resume", "seek", "predict":
					entered, returnRead := make(chan struct{}), make(chan struct{})
					fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
						close(entered)
						select {
						case <-returnRead:
						case <-time.After(5 * time.Second):
							return 0, context.DeadlineExceeded
						}
						p[0] = 'A'
						return len(p), nil
					}
					if kind == "predict" {
						h.lastOff = ramAt - mb
						h.predictChunk(ramAt, 4*mb, false)
					} else {
						if kind == "seek" {
							h.nativeReader = &fakeReader{}
							h.lastOff = 10 * mb
						}
						raCache.Put(h.path, ramAt, ramAt+4095, make([]byte, 4096))
						readBytes(t, h, 4096, ramAt)
					}
					select {
					case <-entered:
					case <-time.After(3 * time.Second):
						close(returnRead)
						t.Fatal("missing fetch")
					}
					replace()
					close(returnRead)
					waitUntil(t, "landing", flightFree(h.path, ramAt))
				case "demand":
					h.state.Store(stateStreaming)
					var finish func()
					fe.aheadFn = func(_ int, _ int64, buf, dest []byte, fill func(int, bool, error)) (int, error) {
						buf[0], dest[0] = 'A', 'A'
						fill(len(dest), false, nil)
						finish = func() {
							fill(len(buf)/2, false, nil)
							fill(len(buf), true, nil)
						}
						return len(dest), nil
					}
					if readBytes(t, h, 128<<10, ramAt)[0] != 'A' || !bytes.Equal(raCache.Get(h.path, ramAt, ramAt), []byte{'A'}) {
						t.Fatal("lost initial demand")
					}
					if got := fetchMetrics.inFlight[demandAhead].Load(); got != 1 {
						t.Fatalf("detached demand = %d, want 1", got)
					}
					replace()
					finish()
				case "pump":
					r := &fakeReader{readFn: func(_ int, p []byte, _ int64) (int, error) { replace(); p[0] = 'A'; return len(p), nil }}
					h.nativePumpChunk(r, ramAt, 4*mb, ramAt)
				}
				if delta := fetchMetrics.discarded[source].Load() - before; delta != 1 {
					t.Errorf("discarded fills = %d, want 1", delta)
				}
				if fetchMetrics.buffers[source].Load() != 0 || fetchMetrics.inFlight[demandAhead].Load() != 0 {
					t.Error("completed fill still owns buffer or demand flight")
				}
				var want []byte
				if seed {
					want = []byte{'B'}
				}
				if got := raCache.Get(h.path, ramAt, ramAt); !bytes.Equal(got, want) {
					t.Fatalf("old fill left %q, want %q", got, want)
				}
			})
		}
	}
}

// Resolve the old open only after the new occupant has registered a
// session and cached bytes. A stale Open has no handle for Release to clean.
func TestRAMStaleOpenDoesNotTouchReplacementSession(t *testing.T) {
	node, _ := useColdScan(t, false, 2)
	path := node.vMeta.Path
	cfg := *gc()
	cfg.PumpOnOpen = false
	globalConfig.Store(&cfg)
	replacement := &PlaybackState{Path: path, Hash: ramOther, IsStopped: true}
	session := &TTFFSession{path: path, hash: ramOther}
	t.Cleanup(func() { sessions.Delete(path); forgetPathFiles(path); tailFillTargets.Delete(path) })
	node.wake = func(context.Context, string, int) error {
		newFileActionHooks(nil).Invalidate(path)
		app.playbackRegistry.Store(path, replacement)
		sessions.Store(path, session)
		tailFillTargets.Store(path, tailFillTarget{ramOther, 2, node.vMeta.Size})
		raCache.Put(path, 0, 0, []byte{'B'})
		return nil
	}
	before := isFileOpen(warmup.FileKey{Hash: testHash, FileIdx: 2})
	if fh, _, errno := node.Open(t.Context(), 0); fh != nil || errno != syscall.EIO {
		t.Fatalf("stale open returned %v", errno)
	}
	if anyLiveHandleFor(path) || isFileOpen(warmup.FileKey{Hash: testHash, FileIdx: 2}) != before || !replacement.IsStopped ||
		session.openedAt.Load() != 0 || !bytes.Equal(raCache.Get(path, 0, 0), []byte{'B'}) {
		t.Fatal("stale open registered or touched the replacement session")
	}
}

func TestRAMStaleResolutionAndRelease(t *testing.T) {
	for _, kind := range []string{"cold", "late", "unresolved", "first-resolution"} {
		t.Run(kind, func(t *testing.T) {
			node, _ := useColdScan(t, kind == "cold", 2)
			path := node.vMeta.Path
			resolve := engineFileList
			if kind != "cold" {
				node.vMeta.URL = "http://x/stream?link=" + testHash
				useEngineFiles(t, nil)
			}
			h := openColdScan(t, node)
			if h.hash != "" {
				t.Fatal("expected unresolved handle")
			}
			if kind == "late" {
				engineFileList = resolve
			}
			if kind == "first-resolution" {
				other := raCache.OpenSource(path, ramOther, 2, h.size)
				defer other.Release()
				if !other.Bind(ramOther, 2, h.size) {
					t.Fatal("first resolution")
				}
			} else {
				raCache.Retire(path)
			}
			raCache.Put(path, 0, 4095, bytes.Repeat([]byte{'B'}, 4096))
			replacement := &TTFFSession{path: path, hash: ramOther}
			sessions.Store(path, replacement)
			t.Cleanup(func() { sessions.Delete(path); lastClosed.Delete(path) })
			if result, errno := h.Read(t.Context(), make([]byte, 4096), 0); errno != syscall.EIO || result != nil {
				t.Fatalf("stale %s resolution returned %v", kind, errno)
			}
			if h.hash != "" {
				t.Fatal("stale handle retained a target")
			}
			if errno := h.Release(t.Context()); errno != 0 {
				t.Fatal(errno)
			}
			if _, timer := app.priorityTimers.Load(path); timer || anyLiveHandleFor(path) {
				t.Fatal("stale release left a timer or handle")
			}
			if now, ok := sessions.Load(path); !ok || now != replacement || replacement.closed.Load() {
				t.Fatal("stale release closed replacement session")
			}
		})
	}
}

func TestRAMDelayedRegistration(t *testing.T) {
	for _, kind := range []string{"unlink", "repair", "remap"} {
		t.Run(kind, func(t *testing.T) {
			useEngineReadPath(t)
			old := ramHandle(t, "/test/delayed.mkv", testHash)
			switch kind {
			case "unlink":
				forceCloseVirtualFile(old.path)
			case "repair":
				newFileActionHooks(nil).Invalidate(old.path)
			case "remap":
				ramHandle(t, old.path, ramOther)
			}
			// Even the original identity returning cannot revive an earlier open.
			current := ramHandle(t, old.path, testHash)
			if r, ok := old.reserveChunk(ramAt, 4*mb, false); ok {
				r.release()
				t.Fatal("stale prediction was admitted")
			}
			r := &fakeReader{readFn: func(_ int, p []byte, _ int64) (int, error) { p[0] = 'A'; return len(p), nil }}
			old.nativePumpChunk(r, ramAt, 4*mb, ramAt)
			if raCache.Exists(old.path, ramAt) {
				t.Fatal("late old pump repopulated retired path")
			}
			current.nativePumpChunk(r, ramAt, 4*mb, ramAt)
			if !raCache.Covered(current.path, ramAt, ramAt+4*mb-1) {
				t.Fatal("replacement could not fill")
			}
		})
	}
}

func TestRAMSharedPumpRetirement(t *testing.T) {
	useEngineReadPath(t)
	origin := ramHandle(t, "/test/shared.mkv", testHash)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ps := &NativePumpState{path: origin.path, cancel: cancel, reader: &fakeReader{}}
	if !origin.publishPump(ps, false, 0) {
		t.Fatal("creator registration")
	}
	defer app.activePumps.Delete(origin.path)
	defer ps.ram.Release()
	defer forgetPathFiles(origin.path)
	loser := &NativePumpState{}
	if origin.publishPump(loser, false, 0) || loser.ram != nil && !loser.ram.Stale() {
		t.Fatal("duplicate pump published or retained its source")
	}
	origin.ram.Release()
	sibling := ramHandle(t, origin.path, testHash)
	sibling.hasSlot.Store(false)
	if !sibling.attachToExistingPump(ps) {
		t.Fatal("same source could not attach after creator release")
	}
	defer sibling.uncountOpen()
	if _, ok := app.activePumps.Load(origin.path); !ok {
		t.Fatal("lost pump on reopen")
	}
	current := ramHandle(t, origin.path, ramOther)
	current.hasSlot.Store(false)
	if current.attachToExistingPump(ps) {
		current.uncountOpen()
		t.Fatal("replacement attached to old pump")
	}
	if sibling.publishPump(&NativePumpState{}, false, 0) {
		t.Fatal("obsolete handle published a pump")
	}
	if pumpForAttach(origin.path) != nil || ctx.Err() == nil {
		t.Fatal("retired pump still running")
	}
}

func TestRAMUnresolvedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name  string
		id    int
		delta int64
		want  bool
	}{
		{"same file", 2, 0, true},
		{"same torrent, different index", 3, 0, false},
		{"same torrent, different size", 2, 1, false},
		{"no index", 2, 0, false},
		{"no hash", 2, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node, _ := useColdScan(t, false, 2)
			nativeBridge = nil // the earlier Open has no engine metadata
			switch tc.name {
			case "no index":
				node.vMeta.URL = "http://x/stream?link=" + testHash
			case "no hash":
				node.vMeta.URL = "http://x/stream?index=2"
			}
			h := openColdScan(t, node)
			if h.hash != "" {
				t.Fatal("expected unresolved Open")
			}
			current := raCache.OpenSource(h.path, testHash, tc.id, h.size+tc.delta)
			defer current.Release()
			if !current.Bind(testHash, tc.id, h.size+tc.delta) {
				t.Fatal("resolve current file")
			}
			data := bytes.Repeat([]byte{'B'}, 4096)
			raCache.Put(h.path, 0, 4095, data)
			dest := make([]byte, len(data))
			// A replacement can land after resolution but before the copy.
			if n := raCache.CopySourceTo(h.path, 0, 4095, dest, h.ram); (n > 0) != tc.want {
				t.Fatal("wrong ownership check at copy time")
			}
			clear(dest)
			result, errno := h.Read(t.Context(), dest, 0)
			if tc.want {
				if errno != 0 || result == nil || !bytes.Equal(dest, data) {
					t.Fatalf("same-file fallback failed, errno %v", errno)
				}
			} else if errno != syscall.EIO || result != nil || bytes.Equal(dest, data) {
				t.Fatalf("unresolved handle read replacement data, errno %v", errno)
			}
		})
	}
}

func TestRAMPumpCannotMirrorReplacement(t *testing.T) {
	useEngineReadPath(t)
	const chunk = mb
	old := ramHandle(t, "/test/head.mkv", useDiskWarmup(t))
	current := ramHandle(t, old.path, useDiskWarmup(t))
	old.usesWarmup, current.usesWarmup = true, true
	raCache.Put(current.path, 0, chunk-1, bytes.Repeat([]byte{'B'}, int(chunk)))
	r := &fakeReader{}
	old.nativePumpChunk(r, 0, chunk, 0)
	current.nativePumpChunk(r, 0, chunk, 0)
	// Wait for the single FIFO writer to process any earlier request for old.
	waitUntil(t, "current head", func() bool { return warmup.DiskWarmup.GetAvailableRange(current.hash, current.fileID) >= chunk })
	if warmup.DiskWarmup.GetAvailableRange(old.hash, old.fileID) != 0 || len(r.readCalls()) != 0 {
		t.Fatal("replacement RAM hit was mirrored into the previous file")
	}
}

func TestRAMStartOverRetiredPump(t *testing.T) {
	fe := useEngineReadPath(t)
	old := ramHandle(t, "/test/new-pump.mkv", testHash)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stale := &NativePumpState{path: old.path, ram: old.ram.Retain(), cancel: cancel}
	defer stale.ram.Release()
	app.activePumps.Store(old.path, stale)
	defer app.activePumps.Delete(old.path)
	h, _ := pumpHandle(old.path, mb)
	h.hash, h.fileID = ramOther, 3
	h.ram = raCache.OpenSource(h.path, h.hash, h.fileID, h.size)
	defer h.ram.Release()
	defer forgetPathFiles(h.path)
	if !h.ram.Bind(h.hash, h.fileID, h.size) {
		t.Fatal("replacement bind")
	}
	h.startNativePump(h.hash, h.fileID)
	if ctx.Err() == nil || fe.readerCount() != 1 {
		t.Fatal("new pump did not replace the stale pump during startup")
	}
	waitUntil(t, "replacement pump to finish", func() bool { return !h.hasSlot.Load() })
	if !raCache.Covered(h.path, 0, mb-1) {
		t.Fatal("replacement did not fill")
	}
}

func TestRAMSubtitleProbeAfterReplacement(t *testing.T) {
	useEngineReadPath(t)
	h := engineHandle("/test/subtitle-probe.mkv", 8)
	h.hash = ""
	h.ram = raCache.OpenSource(h.path, testHash, h.fileID, h.size)
	defer h.ram.Release()
	probe := subtitleProbe{ctx: t.Context(), h: h, sample: []byte("AAAA")}
	current := raCache.OpenSource(h.path, ramOther, h.fileID, h.size)
	defer current.Release()
	if !current.Bind(ramOther, h.fileID, h.size) {
		t.Fatal("replacement bind")
	}
	raCache.Put(h.path, 0, 7, []byte("BBBBBBBB"))
	dst := make([]byte, 4)
	if n, err := probe.ReadAt(dst, 4); err == nil || n != 0 || string(dst) == "BBBB" {
		t.Fatal("unresolved probe copied the replacement outside its own sample")
	}
}

// Replace the file when projection checks its handle context, after the
// raw sample has been assembled but before FUSE commits delivery.
type replaceDuringProjection struct {
	context.Context
	replace func()
}

func (c *replaceDuringProjection) Err() error {
	c.replace()
	return c.Context.Err()
}

func TestRAMSubtitleDeliveryAfterReplacement(t *testing.T) {
	for _, resolved := range []bool{false, true} {
		t.Run(fmt.Sprintf("resolved=%t", resolved), func(t *testing.T) {
			fe := useEngineReadPath(t)
			data, _ := subtitleViewFixture(t)
			h := engineHandle("/test/subtitle-delivery.mkv", int64(len(data)))
			h.ram = raCache.OpenSource(h.path, testHash, h.fileID, h.size)
			defer h.ram.Release()
			if resolved {
				if !h.ram.Bind(testHash, h.fileID, h.size) {
					t.Fatal("initial bind")
				}
				useVerifiedSubtitleMetadata(t, fe, data)
			} else {
				h.hash = ""
			}
			raCache.Put(h.path, 0, h.size-1, data)
			h.subtitleView = &subtitleView{handleCtx: &replaceDuringProjection{t.Context(), sync.OnceFunc(func() { raCache.Retire(h.path) })}}
			before := deliverySnapshot().TorrentBytes
			result, errno := h.Read(t.Context(), make([]byte, len(data)), 0)
			delivered := deliverySnapshot().TorrentBytes - before
			if !h.ram.Stale() {
				t.Fatal("replacement did not run")
			}
			if resolved {
				if errno != 0 || result == nil || delivered != h.size {
					t.Fatal("resolved sample lost its original delivery")
				}
			} else if errno != syscall.EIO || result != nil || delivered != 0 {
				t.Fatalf("stale unresolved delivery returned %v, credited %d bytes", errno, delivered)
			}
		})
	}
}

func TestRAMUnresolvedMissCannotAttachToExistingPump(t *testing.T) {
	node, _ := useColdScan(t, false, 2)
	path, size := node.vMeta.Path, node.vMeta.Size
	old := raCache.OpenSource(path, ramOther, 2, size)
	defer old.Release()
	if !old.Bind(ramOther, 2, size) {
		t.Fatal("original bind")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ps := &NativePumpState{path: path, ram: old, cancel: cancel, reader: &fakeReader{}, refCount: 1}
	app.activePumps.Store(path, ps)
	defer app.activePumps.Delete(path)
	node.vMeta.URL = "http://x/stream?link=" + testHash
	resolve := engineFileList
	useEngineFiles(t, nil)
	h := openColdScan(t, node)
	h.claimPumpStart() // exercise demand without launching a background reader
	before := globalOpenTracker.CountByHash(testHash)
	if _, errno := h.Read(t.Context(), make([]byte, 4096), 0); errno != syscall.EIO {
		t.Fatalf("unresolved miss returned %v", errno)
	}
	if h.hasSlot.Load() || h.pumpState != nil || h.nativeReader != nil || ps.refCount != 1 ||
		globalOpenTracker.IsPathOpen(path) || ctx.Err() != nil {
		t.Fatal("pending file attached to or displaced the previous pump")
	}
	engineFileList = resolve
	readColdScan(t, h, 0, 4096)
	if h.hash != testHash || h.fileID != 2 || ctx.Err() == nil || h.pumpState == ps {
		t.Fatal("late target resolution did not retire the previous reader")
	}
	if h.Release(t.Context()) != 0 || globalOpenTracker.CountByHash(testHash) != before ||
		globalOpenTracker.IsPathOpen(path) || ps.refCount != 1 {
		t.Fatal("late target resolution changed an unrelated open count")
	}
}

// Hold both progressive completions. A late callback must neither block
// the replacement nor free its flight for a duplicate fetch or gap repair.
func TestRAMReplacementDemandFlight(t *testing.T) {
	for _, tc := range []struct {
		name, hash string
		index      int
	}{
		{"new torrent", ramOther, 3},
		{"new index", testHash, 4},
		{"retire and reopen", testHash, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fe := useEngineReadPath(t)
			synctest.Test(t, func(t *testing.T) {
				const path = "/test/flight.mkv"
				const block = 128 << 10
				var finish [2]func()
				fe.aheadFn = func(i int, _ int64, buf, dest []byte, fill func(int, bool, error)) (int, error) {
					if i >= len(finish) {
						fill(0, true, nil)
						return 0, context.Canceled
					}
					copy(buf, bytes.Repeat([]byte{byte('A' + i)}, 2*block))
					copy(dest, buf)
					fill(block, false, nil)
					finish[i] = sync.OnceFunc(func() { fill(2*block, true, nil) })
					return len(dest), nil
				}
				a := ramHandle(t, path, testHash)
				a.state.Store(stateStreaming)
				readBytes(t, a, block, ramAt)
				defer finish[0]()
				if tc.name == "retire and reopen" {
					raCache.Retire(path)
				}
				b := ramFileHandle(t, path, tc.hash, tc.index)
				b.state.Store(stateStreaming)
				repair, ok := b.reserveChunk(ramAt, raCache.ChunkSize(path), false)
				if !ok {
					t.Fatal("obsolete demand blocked the replacement's gap repair")
				}
				start := time.Now()
				got := readBytes(t, b, block, ramAt)
				want := bytes.Repeat([]byte{'B'}, block)
				if time.Since(start) != 0 || !bytes.Equal(got, want) || finish[1] == nil {
					t.Fatal("replacement waited for the old flight or read old bytes")
				}
				defer finish[1]()
				if repair.current() {
					t.Fatal("existing gap repair did not yield to replacement demand")
				}
				repair.release()
				finish[0]()
				if r, ok := b.reserveChunk(ramAt, raCache.ChunkSize(path), false); ok {
					r.release()
					t.Fatal("gap repair displaced the replacement demand")
				}
				follower := ramFileHandle(t, path, tc.hash, tc.index)
				follower.state.Store(stateStreaming)
				dedup := fetchFlightDedupCount.Load()
				go func() {
					synctest.Wait()
					finish[1]()
				}()
				got = readBytes(t, follower, block, ramAt+block)
				if !bytes.Equal(got, want) || len(fe.aheadCalls()) != 2 || fetchFlightDedupCount.Load() != dedup+1 {
					t.Fatal("same-file follower lost the replacement flight")
				}
				app.inFlightFetches.Range(func(_, _ any) bool { t.Error("completed flight retained"); return false })
			})
		})
	}
}
