package daemon

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/warmup"
)

// The daemon tests share a process-wide cache with a live writer. Substitute
// only the checked read so the legacy cache and RAM are real fallback traps.
func useCheckedRead(t *testing.T, h *MkvHandle, block int64) {
	t.Helper()
	useDiskWarmup(t)
	h.usesWarmup = true
	cfg := *gc()
	cfg.VerifyCacheBlocks = true
	globalConfig.Store(&cfg)
	oldRead, oldResident := readCheckedWindow, checkedResident
	oldLive := torrentLive
	torrentLive = func(string) bool { return true }
	checkedResident = func(string, int, int64, int64, []byte) bool { return false }
	readCheckedWindow = func(_ *warmup.DiskWarmupCache, ctx context.Context, key warmup.FileKey, size, off int64, dst []byte, repair func(context.Context, int64, []byte) error) (int, warmup.CheckedOrigins, error) {
		if key.Hash != h.hash || key.FileIdx != h.fileID || size != h.size || off+int64(len(dst)) > size {
			t.Fatal("wrong checked identity or unclamped request")
		}
		buf := make([]byte, min(mb, size-block))
		if err := repair(ctx, block, buf); err != nil {
			return 0, warmup.CheckedOrigins{}, err
		}
		start := max(block, off)
		fillPattern(dst[:start-off], off)
		copy(dst[start-off:], buf[start-block:])
		return len(dst), warmup.CheckedOrigins{Head: int(start - off)}, nil
	}
	t.Cleanup(func() {
		waitUntil(t, "checked reads to drain", func() bool { return len(checkedReadSlots) == 0 })
		readCheckedWindow, checkedResident, torrentLive = oldRead, oldResident, oldLive
	})
}

func TestCheckedReadRepairsBeforeRAMAndAccountsOnce(t *testing.T) {
	engine := &subtitleDemandProbeEngine{fakeEngine: useEngineReadPath(t)}
	nativeBridge = engine
	h := engineHandle("/test/checked.mkv", 100*mb)
	useCheckedRead(t, h, mb)
	h.state.Store(stateStreaming)
	h.hasSlot.Store(false)
	raCache.Put(h.path, 0, 4*mb-1, make([]byte, 4*mb))
	s := &TTFFSession{path: h.path, hash: h.hash, size: h.size}
	sessions.Store(h.path, s)
	defer sessions.Delete(h.path)
	engine.blockContextFn = func(ctx context.Context, hash string, id int, off int64, dst []byte) (int, error) {
		if !torr.RequiresVerifiedDemand(ctx) || len(masterDataSemaphore) != 1 {
			t.Error("repair bypassed verification or slot admission")
		}
		clear(dst) // demand alone must not supply the result
		return engine.FetchBlock(hash, id, off, dst)
	}
	engine.blockFn = func(_ int, _ int64, dst []byte) (int, error) { return len(dst), nil }
	var copies atomic.Int32
	checkedResident = func(hash string, id int, size, off int64, dst []byte) bool {
		if hash != h.hash || id != h.fileID || size != h.size || off != mb || len(dst) != int(mb) {
			t.Error("incorrect verified copy range")
		}
		if copies.Add(1) == 1 {
			return false
		}
		fillPattern(dst, off)
		return true
	}
	const off = mb - 512
	check := checkEngineRoute(t, 1<<20, 0, 1<<20, 0)
	readColdScan(t, h, off, 4096)
	check()
	if got := engine.blockCalls(); len(got) != 1 || got[0] != (blockCall{h.hash, h.fileID, mb, int(mb)}) || engine.demandSize != h.size || len(engine.aheadCalls()) != 0 || len(masterDataSemaphore) != 0 {
		t.Fatal("expected one full-block demand and a released slot")
	}
	d := s.deliverySnapshot()
	if d.FetchBytes != 3584 || d.WarmupHeadBytes != 512 || s.reads.Load() != 1 || s.bytesRead.Load() != 4096 ||
		s.bytesWarmupHead.Load() != 512 || s.bytesFetchBlock.Load() != 3584 || s.lastEnd.Load() != off+4096 {
		t.Fatal("repair inflated viewer bytes, origin, reads or progress")
	}
}

func TestCheckedReadMixedWindowsAndOverlappingRepairs(t *testing.T) {
	engine := useEngineReadPath(t)
	h := engineHandle("/test/mixed.mkv", 3*mb)
	useCheckedRead(t, h, 0)
	s := &TTFFSession{path: h.path, hash: h.hash, size: h.size}
	sessions.Store(h.path, s)
	defer sessions.Delete(h.path)
	checkedResident = func(_ string, _ int, _, off int64, dst []byte) bool {
		fillPattern(dst, off)
		return true
	}
	readCheckedWindow = func(_ *warmup.DiskWarmupCache, ctx context.Context, _ warmup.FileKey, _, off int64, dst []byte, repair func(context.Context, int64, []byte) error) (int, warmup.CheckedOrigins, error) {
		for _, start := range []int64{0, mb - 4096} {
			if err := repair(ctx, start, make([]byte, mb)); err != nil {
				t.Fatal(err)
			}
		}
		fillPattern(dst, off)
		return len(dst), warmup.CheckedOrigins{Head: 123, Tail: 456}, nil
	}
	readColdScan(t, h, mb-2048, 4096)
	d := s.deliverySnapshot()
	if d.FetchBytes != 4096-579 || d.WarmupHeadBytes != 123 || d.WarmupTailBytes != 456 ||
		s.reads.Load() != 1 || s.bytesRead.Load() != 4096 || s.bytesWarmupTail.Load() != 456 {
		t.Fatal("accounted overlapping repair buffers instead of delivered ranges")
	}
	engineQuiet(t, engine)
}

func TestCheckedReadAvoidsPostReadEngineStats(t *testing.T) {
	engine := useEngineReadPath(t)
	h := engineHandle("/test/resident.mkv", 100*mb)
	useCheckedRead(t, h, 0)
	clk := usePaceClock(t)
	registerPump(t, h.path, true)
	pumpStateFor(h.path).pacedUntil.Store(clk.now().Add(pacePark).UnixNano())
	s := &TTFFSession{path: h.path, hash: h.hash, fileIndex: h.fileID, size: h.size}
	sessions.Store(h.path, s)
	defer sessions.Delete(h.path)
	oldPeers, oldRefetched := sessionActivePeers, stallRefetched
	defer func() { sessionActivePeers, stallRefetched = oldPeers, oldRefetched }()
	sessionActivePeers = func(string) int { t.Error("post-read peer lookup"); return 1 }
	stallRefetched = func(string, int, int64, int, time.Time) bool {
		t.Error("post-read piece lookup")
		return false
	}
	checkedResident = func(_ string, _ int, _, off int64, dst []byte) bool {
		fillPattern(dst, off)
		return true
	}
	timing := &ReadTiming{StartTime: time.Now().Add(-2 * ttffStallDuration)}
	n, errno := h.readChecked(t.Context(), make([]byte, 4096), 0, false, timing)
	if errno != 0 || n != 4096 || s.stallCount.Load() != 1 || s.servedByNet.Load() {
		t.Fatal("missed stall or credited resident bytes as proof of swarm activity")
	}
	if fillPace.stalls.Load() != 0 {
		t.Fatal("resident repair counted as a read-ahead miss while the pump was parked")
	}
	engineQuiet(t, engine)
}

func TestCheckedReadDefaultAndOrdinaryMiss(t *testing.T) {
	engine := useEngineReadPath(t)
	h := engineHandle("/test/unchecked.mkv", 100*mb)
	useCheckedRead(t, h, 0)
	cfg := *gc()
	cfg.VerifyCacheBlocks = false
	globalConfig.Store(&cfg)
	calls := 0
	readCheckedWindow = func(_ *warmup.DiskWarmupCache, _ context.Context, _ warmup.FileKey, _, _ int64, _ []byte, _ func(context.Context, int64, []byte) error) (int, warmup.CheckedOrigins, error) {
		calls++
		return 0, warmup.CheckedOrigins{}, nil
	}
	raCache.Put(h.path, 0, 4*mb-1, pattern(int(4*mb)))
	readColdScan(t, h, 0, 4096)
	if calls != 0 {
		t.Fatal("disabled read performed a check")
	}
	enabled := cfg
	enabled.VerifyCacheBlocks = true
	globalConfig.Store(&enabled)
	readColdScan(t, h, 0, 4096)
	if calls != 1 {
		t.Fatal("strict read skipped claim lookup")
	}
	engineQuiet(t, engine)
}

// An earlier unresolved open may still match the RAM identity established
// by another handle. That does not establish whether an SSD block is claimed.
func TestCheckedReadUnresolvedMatchingRAM(t *testing.T) {
	const n = 4096
	for _, name := range []string{"head", "head edge", "past head", "before tail", "tail edge", "tail", "disabled", "no warmup"} {
		t.Run(name, func(t *testing.T) {
			node, engine := useColdScan(t, false, 2)
			nativeBridge = nil
			h := openColdScan(t, node)
			if h.hash != "" {
				t.Fatal("expected unresolved open")
			}
			// Late resolution also fails. Keep a bridge present so an
			// incorrect fallthrough to a responsive tail fetch is visible.
			nativeBridge = engine
			useEngineFiles(t, staleStubFiles()[1:])
			current := raCache.OpenSource(h.path, testHash, 2, h.size)
			defer current.Release()
			if !current.Bind(testHash, 2, h.size) {
				t.Fatal("bind current file")
			}
			useDiskWarmup(t)
			cfg := *gc()
			cfg.VerifyCacheBlocks = name != "disabled"
			globalConfig.Store(&cfg)
			h.usesWarmup = name != "no warmup"
			off := int64(0)
			switch name {
			case "head edge":
				off = warmup.FileSize - 1
			case "past head":
				off = warmup.FileSize
			case "before tail":
				off = warmup.TailStart(h.size) - n
			case "tail edge":
				off = warmup.TailStart(h.size) - n + 1
			case "tail":
				off = warmup.TailStart(h.size)
			}
			data := bytes.Repeat([]byte{'B'}, n)
			raCache.Put(h.path, off, off+n-1, data)
			dst := make([]byte, n)
			if raCache.CopySourceTo(h.path, off, off+n-1, dst, h.ram) != n {
				t.Fatal("same-file RAM setup failed")
			}
			clear(dst)
			res, errno := h.Read(t.Context(), dst, off)
			switch name {
			case "disabled", "no warmup", "past head", "before tail":
				if errno != 0 || res == nil || !bytes.Equal(dst, data) {
					t.Fatalf("ordinary matching RAM unavailable, errno %v", errno)
				}
			default:
				if errno != syscall.EIO || res != nil || bytes.Equal(dst, data) {
					t.Fatalf("unresolved window was served, errno %v", errno)
				}
			}
			engineQuiet(t, engine.fakeEngine)
		})
	}
}

func TestCheckedReadPartialOrDamagedClaimNeverFallsThrough(t *testing.T) {
	engine := useEngineReadPath(t)
	h := engineHandle("/test/partial.mkv", 100*mb)
	useCheckedRead(t, h, 0)
	h.hash = useDiskWarmup(t)
	writeHead(t, h.hash, h.fileID, 8192)
	raCache.Put(h.path, 0, 4*mb-1, pattern(int(4*mb)))
	for _, status := range []error{nil, io.ErrUnexpectedEOF} {
		readCheckedWindow = func(_ *warmup.DiskWarmupCache, _ context.Context, _ warmup.FileKey, _, _ int64, dst []byte, _ func(context.Context, int64, []byte) error) (int, warmup.CheckedOrigins, error) {
			fillPattern(dst, 0)
			return 512, warmup.CheckedOrigins{Head: 512}, status
		}
		if result, errno := h.Read(t.Context(), make([]byte, 4096), 0); result != nil || errno != syscall.EIO {
			t.Fatal("partial claim fell through to the legacy head or RAM")
		}
	}
	engineQuiet(t, engine)
}

func TestCheckedReadSaturatedAdmission(t *testing.T) {
	engine := useEngineReadPath(t)
	h := engineHandle("/test/queued.mkv", 100*mb)
	useCheckedRead(t, h, 0)
	prev := checkedReadSlots
	defer func() { checkedReadSlots = prev }()
	synctest.Test(t, func(t *testing.T) {
		checkedReadSlots = make(chan struct{}, 1)
		checkedReadSlots <- struct{}{}
		if result, errno := h.Read(context.Background(), make([]byte, 4096), 0); result != nil || errno != syscall.ETIMEDOUT {
			t.Fatalf("admission returned %v, want FUSE timeout", errno)
		}
		if len(checkedReadSlots) != 1 {
			t.Fatal("queue waiter released a different worker's slot")
		}
	})
	engineQuiet(t, engine)
}

func TestCheckedReadPresentsSubtitlesAfterRepair(t *testing.T) {
	engine := useEngineReadPath(t)
	data, track := subtitleViewFixture(t)
	h := engineHandle("/test/checked-subtitles.mkv", int64(len(data)))
	h.subtitleView = new(subtitleView)
	useCheckedRead(t, h, 0)
	useVerifiedSubtitleMetadata(t, engine, data)
	checkedResident = func(_ string, _ int, _, off int64, dst []byte) bool {
		return copy(dst, data[off:]) == len(dst)
	}
	got := readBytes(t, h, len(data), 0)
	if got[track] == data[track] || !bytes.Equal(got[:track], data[:track]) {
		t.Fatal("verified raw bytes bypassed subtitle presentation")
	}
}

func TestCheckedReadRejectsUnverifiedResults(t *testing.T) {
	for _, tc := range []string{"short", "error", "new session", "cancelled", "invalid range", "missing final proof", "stale", "released", "force closed"} {
		t.Run(tc, func(t *testing.T) {
			engine := useEngineReadPath(t)
			h := engineHandle("/test/rejected.mkv", 100*mb)
			useCheckedRead(t, h, 0)
			s := &TTFFSession{path: h.path, hash: h.hash, size: h.size}
			sessions.Store(h.path, s)
			defer sessions.Delete(h.path)
			h.ram = raCache.OpenSource(h.path, h.hash, h.fileID, h.size)
			defer h.ram.Release()
			if !h.ram.Bind(h.hash, h.fileID, h.size) {
				t.Fatal("bind")
			}
			raCache.Put(h.path, 0, 4*mb-1, make([]byte, 4*mb))
			var copies atomic.Int32
			checkedResident = func(string, int, int64, int64, []byte) bool {
				return copies.Add(1) > 1 && tc != "missing final proof"
			}
			engine.blockFn = func(_ int, _ int64, dst []byte) (int, error) {
				switch tc {
				case "cancelled":
					return 0, context.Canceled
				case "invalid range":
					return 0, torr.ErrProbeFile
				case "short":
					return len(dst) - 1, nil
				case "new session":
					s.closed.Store(true)
					sessions.Store(h.path, &TTFFSession{path: h.path, hash: h.hash, size: h.size})
					return 0, io.ErrUnexpectedEOF
				case "error":
					return len(dst), io.ErrUnexpectedEOF
				case "stale":
					replacement := raCache.OpenSource(h.path, h.hash, h.fileID+1, h.size)
					defer replacement.Release()
					if !replacement.Bind(h.hash, h.fileID+1, h.size) {
						t.Error("replacement bind")
					}
				case "released":
					h.released.Store(true)
				case "force closed":
					h.mu.Lock()
					h.forceClosed = true
					h.mu.Unlock()
				}
				return len(dst), nil
			}
			if res, errno := h.Read(context.Background(), make([]byte, 4096), 0); res != nil || errno != syscall.EIO {
				t.Fatalf("unsafe read: result present=%t errno=%v", res != nil, errno)
			}
			want := int64(0)
			if tc == "error" || tc == "short" {
				want = 1
			}
			if tc == "new session" && mustSession(t, h.path).play.failures.Load() != 0 {
				t.Error("old checked failure credited a replacement session")
			}
			if got := s.play.failures.Load(); got != want || s.failedReads.Load() != 0 || s.readFailed.Load() {
				t.Errorf("play failures = %d, want %d with unchanged session verdict", got, want)
			}
			if len(engine.blockCalls()) != 1 || len(engine.aheadCalls()) != 0 {
				t.Fatal("failure bypassed strict path or started unchecked fallback")
			}
		})
	}
}

func TestCheckedReadColdTailAndRefusedWake(t *testing.T) {
	for _, resident := range []bool{false, true} {
		node, engine := useColdScan(t, true, 1)
		h := openColdScan(t, node)
		useCheckedRead(t, h, h.size-mb)
		torrentLive = func(string) bool { return false }
		engine.wakeFn = func(context.Context, string, int) error { return native.ErrNotStored }
		checkedResident = func(_ string, id int, size, off int64, dst []byte) bool {
			if id != 2 || size != h.size || off != h.size-mb {
				t.Error("wrong cold repair target")
			}
			fillPattern(dst, off)
			return resident
		}
		if resident {
			got := readBytes(t, h, 4096, h.size-123)
			if !bytes.Equal(got, wantPattern(123, h.size-123)) {
				t.Fatal("EOF mismatch")
			}
			engineQuiet(t, engine.fakeEngine)
		} else {
			for range 2 {
				if res, errno := h.Read(context.Background(), make([]byte, 4096), h.size-123); res != nil || errno != syscall.EIO {
					t.Fatal("missing record not refused")
				}
			}
			if engine.wakeCount() != 1 || engine.demand.Load() != 0 || !h.wakeRefused.Load() {
				t.Fatal("missing record bypassed stored-only wake")
			}
		}
	}
}

func TestCheckedReadBudgetGatesFullRange(t *testing.T) {
	engine, s, h := wireEnv(t)
	useCheckedRead(t, h, warmup.FileSize)
	torrentLive = func(string) bool { return false }
	h.hasSlot.Store(false)
	if res, errno := h.Read(context.Background(), make([]byte, 4096), warmup.FileSize-512); res != nil || errno != syscall.EIO || s.refusedReads.Load() != 1 {
		t.Fatal("cross-window repair escaped reader budget")
	}
	engineQuiet(t, engine)
}

func TestCheckedReadAbandonedWorker(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		engine := useEngineReadPath(t)
		h := engineHandle("/test/abandoned.mkv", 100*mb)
		useCheckedRead(t, h, 0)
		h.hasSlot.Store(false)
		synctest.Test(t, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			release := make(chan struct{})
			defer close(release)
			engine.blockFn = func(_ int, _ int64, dst []byte) (int, error) {
				if cancel {
					stop()
				}
				<-release
				fillPattern(dst, 0)
				return len(dst), nil
			}
			want := syscall.ETIMEDOUT
			if cancel {
				want = syscall.EINTR
			}
			dst := make([]byte, 4096)
			if res, errno := h.Read(ctx, dst, 0); res != nil || errno != want {
				t.Fatalf("timeout errno=%v want %v", errno, want)
			}
			if len(checkedReadSlots) != 1 || len(masterDataSemaphore) != 1 {
				t.Error("abandoned read released admission before actual exit")
			}
			clear(dst)
		})
		if len(checkedReadSlots) != 0 || len(masterDataSemaphore) != 0 {
			t.Fatal("abandoned worker held admission after exit")
		}
	}
}

func TestCheckedReadTimeoutAfterPause(t *testing.T) {
	for _, next := range []string{"active", "closed", "replacement", "unregistered"} {
		t.Run(next, func(t *testing.T) {
			engine := useEngineReadPath(t)
			resetSessionState(t)
			h := engineHandle("/test/checked-pause.mkv", 100*mb)
			useCheckedRead(t, h, 0)
			register := func() { ttffRegister(h.path, h.size, h.hash, h.fileID, false, false) }
			var previous uint64
			if next != "unregistered" {
				register()
				old := mustSession(t, h.path)
				previous = old.id
				old.closeSession()
			}
			var bound bool
			var resumed *TTFFSession
			var elapsedMS int64
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				engine.blockFn = func(_ int, _ int64, _ []byte) (int, error) {
					<-release
					return 0, native.ErrLiveReadTimeout
				}
				start := time.Now()
				if res, errno := h.Read(t.Context(), make([]byte, 4096), 0); res != nil || errno != syscall.ETIMEDOUT {
					t.Fatalf("checked read returned %v, %v", res, errno)
				}
				elapsedMS = time.Since(start).Milliseconds()
				if len(checkedReadSlots) != 1 {
					t.Fatal("expected a pending worker")
				}
				// The first post-pause read owns a linked session before its
				// worker can outlive it. A worker cannot create one at exit.
				if v, ok := sessions.Load(h.path); ok {
					cur := v.(*TTFFSession)
					resumed = cur
					bound = cur.resumedFrom == previous
					if next != "active" {
						cur.closeSession()
					}
				}
				if next == "replacement" || next == "unregistered" {
					register()
				}
				time.Sleep(2 * time.Second) // evidence arrives after the terminal reply
			})
			if bound != (next != "unregistered") {
				t.Errorf("session bound before dispatch = %v", bound)
			}
			if resumed != nil {
				var summary playSummary
				summary.merge(resumed)
				got := summary.failureTiming()
				if next == "active" {
					if got == nil || got.FirstMS != elapsedMS || got.LastMS != elapsedMS || got.RecoveryMS != nil {
						t.Errorf("resumed timeout at %d ms, timing=%+v", elapsedMS, got)
					}
				} else if got != nil || summary.failures != 0 {
					t.Error("closed session credited late evidence")
				}
			}
			if next == "closed" {
				if _, ok := sessions.Load(h.path); ok {
					t.Error("abandoned worker created another resume")
				}
				return
			}
			current := mustSession(t, h.path)
			want := int64(0)
			if next == "active" {
				want = 1
			} else {
				var summary playSummary
				summary.merge(current)
				if summary.failureTiming() != nil || current.play.timeline.failures != 0 {
					t.Error("worker attributed timing to a new session")
				}
			}
			if current.failedReads.Load() != want || current.play.failures.Load() != want {
				t.Errorf("session failures=%d, play failures=%d, want %d", current.failedReads.Load(), current.play.failures.Load(), want)
			}
		})
	}
}

func TestCheckedReadRecoveryBeforeTimeoutEvidence(t *testing.T) {
	for _, recovered := range []bool{false, true} {
		engine := useEngineReadPath(t)
		resetSessionState(t)
		h := engineHandle("/test/checked-retry.mkv", 100*mb)
		useCheckedRead(t, h, 0)
		var s *TTFFSession
		var terminalMS int64
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			// Both the initial open and the reply use the synthetic clock.
			ttffRegister(h.path, h.size, h.hash, h.fileID, false, false)
			s = mustSession(t, h.path)
			s.confirmed.Store(true)
			release := make(chan struct{})
			defer close(release)
			engine.blockFn = func(_ int, _ int64, _ []byte) (int, error) {
				<-release
				return 0, native.ErrLiveReadTimeout
			}
			serve := func() {
				d := &deliveryRequest{startedAt: time.Now().UnixNano()}
				ctx := context.WithValue(t.Context(), deliveryKey{}, d)
				stageRead(ctx, h.path, srcRACacheHit, time.Millisecond, 1<<20, 0, stallRolePrimary)
				d.commit(1 << 20)
			}
			serve()
			if res, errno := h.Read(t.Context(), make([]byte, 4096), 0); res != nil || errno != syscall.ETIMEDOUT {
				t.Fatalf("checked read returned %v, %v", res, errno)
			}
			terminalMS = time.Since(start).Milliseconds()
			time.Sleep(2 * time.Second)
			if recovered {
				serve() // the worker still has not returned the timeout evidence
			}
		})
		var summary playSummary
		summary.merge(s)
		timing := summary.failureTiming()
		if timing == nil || timing.FirstMS != terminalMS || timing.LastMS != terminalMS ||
			recovered != (timing.RecoveryMS != nil) || recovered && *timing.RecoveryMS != 2000 {
			t.Errorf("recovered=%t: terminal=%d ms, timing=%+v", recovered, terminalMS, timing)
		}
		want := playInterrupted
		if recovered {
			want = playServed
		}
		if got := summary.outcome(); got != want || summary.failures != 1 || s.failedReads.Load() != 1 {
			t.Errorf("recovered=%t: got %s, want %s, failures=%d, session failures=%d", recovered,
				playOutcomeNames[got], playOutcomeNames[want], summary.failures, s.failedReads.Load())
		}
	}
}

func TestCheckedReadRequestOwnerPinned(t *testing.T) {
	resetSessionState(t)
	const path = "/test/checked-owner.mkv"
	missing := context.WithValue(t.Context(), deliveryKey{}, new(deliveryRequest))
	if sessionForRequest(missing, path) != nil {
		t.Fatal("found an unregistered owner")
	}
	first := &TTFFSession{path: path}
	sessions.Store(path, first)
	active := context.WithValue(t.Context(), deliveryKey{}, new(deliveryRequest))
	if sessionForRequest(active, path) != first {
		t.Fatal("failed to bind first owner")
	}
	first.closed.Store(true)
	sessions.Store(path, &TTFFSession{path: path})
	if sessionForRequest(missing, path) != nil || sessionForRequest(active, path) != nil {
		t.Fatal("subsequent repair adopted a replacement session")
	}
}
