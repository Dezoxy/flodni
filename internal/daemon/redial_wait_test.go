package daemon

import (
	"context"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func setReadRedial(enabled bool) {
	cfg := *gc()
	cfg.RedialDroppedPeer = enabled
	globalConfig.Store(&cfg)
}

func redialSession(h *MkvHandle) *PlaybackState {
	ps := &PlaybackState{Path: h.path, Hash: h.hash}
	app.playbackRegistry.Store(h.path, ps)
	return ps
}

func checkNoRedialWaits(t *testing.T) {
	t.Helper()
	redialWaits.Range(func(_, _ any) bool {
		t.Error("fetch left a wait registered")
		return false
	})
}

func TestRedialWaitOnlyForSameLivePlayback(t *testing.T) {
	useEngineReadPath(t)
	setReadRedial(true)
	player := ramFileHandle(t, "/test/player.mkv", testHash, 1)
	redialSession(player).confirmWebhook(time.Now(), true, false)
	h := ramFileHandle(t, "/test/scan.mkv", testHash, 2)
	ps := redialSession(h)
	ps.ReadCount, ps.LastSeekOff, ps.LastReadAt = 4, ramAt, time.Now()
	w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
	defer w.end()
	if !ps.IsInferredPlayback() || redialPlaybackWaiting(testHash) {
		t.Fatal("inferred reads or a confirmed sibling qualified a scan")
	}
	ps.confirmWebhook(time.Now(), true, false)
	// Losing the pump reference need not end a live foreground read.
	h.refDropped.Store(true)
	if !redialPlaybackWaiting(testHash) || redialPlaybackWaiting(ramOther) {
		t.Fatal("late confirmation did not qualify exactly the waiting source")
	}
	ps.mu.Lock()
	ps.IsStopped = true
	ps.mu.Unlock()
	if redialPlaybackWaiting(testHash) {
		t.Fatal("stopped session still qualified")
	}
}

func TestRedialWaitRechecksIdentity(t *testing.T) {
	for name, invalidate := range map[string]func(*testing.T, *MkvHandle){
		"disabled": func(_ *testing.T, _ *MkvHandle) { setReadRedial(false) },
		"released": func(_ *testing.T, h *MkvHandle) { h.released.Store(true) },
		"orphan":   func(_ *testing.T, h *MkvHandle) { app.activeHandles.Delete(h) },
		"closed":   func(_ *testing.T, h *MkvHandle) { h.forceClosed = true },
		"replaced session": func(_ *testing.T, h *MkvHandle) {
			redialSession(h).confirmWebhook(time.Now(), true, false)
		},
		"other hash": func(_ *testing.T, h *MkvHandle) { h.hash = ramOther },
		"other file": func(_ *testing.T, h *MkvHandle) { h.fileID++ },
		"retired source": func(t *testing.T, h *MkvHandle) {
			ramFileHandle(t, h.path, h.hash, h.fileID+1)
			ramFileHandle(t, h.path, h.hash, h.fileID)
		},
		"target removed": func(_ *testing.T, h *MkvHandle) { tailFillTargets.Delete(h.path) },
		"became probe": func(t *testing.T, h *MkvHandle) {
			player := ramHandle(t, h.path, h.hash)
			player.isPrimaryHandle.Store(true)
			player.streamedOnce.Store(true)
			player.lastRead.Store(time.Now().UnixNano())
		},
	} {
		t.Run(name, func(t *testing.T) {
			useEngineReadPath(t)
			setReadRedial(true)
			h := ramHandle(t, "/test/reader.mkv", testHash)
			redialSession(h).confirmWebhook(time.Now(), true, false)
			w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
			defer w.end()
			if !redialPlaybackWaiting(testHash) {
				t.Fatal("live read missing")
			}
			invalidate(t, h)
			if redialPlaybackWaiting(testHash) {
				t.Fatal("stale read still qualified")
			}
		})
	}
}

func TestRedialWaitIndependentCalls(t *testing.T) {
	useEngineReadPath(t)
	setReadRedial(true)
	h := ramHandle(t, "/test/reader.mkv", testHash)
	redialSession(h).confirmWebhook(time.Now(), true, false)
	source := h.subtitleTarget()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	setReadRedial(false)
	if n := testing.AllocsPerRun(100, func() {
		h.beginRedialWait(ctx, source, false).end()
	}); n != 0 {
		t.Fatalf("disabled wait allocated %v times", n)
	}
	setReadRedial(true)
	ended := h.beginRedialWait(ctx, source, false)
	ended.end()
	if ended == nil || ended.current() {
		t.Fatal("an old range snapshot could still return a completed fetch")
	}
	if w := h.beginRedialWait(ctx, source, true); w != nil {
		w.end()
		t.Fatal("probe registered")
	}
	w := h.beginRedialWait(ctx, source, false)
	defer w.end()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 50 {
				other := h.beginRedialWait(t.Context(), source, false)
				other.end()
				if !redialPlaybackWaiting(testHash) {
					t.Error("one call removed another's wait")
					return
				}
			}
		})
	}
	wg.Wait()
	cancel()
	if redialPlaybackWaiting(testHash) {
		t.Fatal("cancelled call or leaked wait still qualified")
	}
}

func TestRedialWaitEndsBeforeDetachedFill(t *testing.T) {
	fe := useEngineReadPath(t)
	setReadRedial(true)
	h := ramHandle(t, "/test/demand.mkv", testHash)
	h.state.Store(stateStreaming)
	redialSession(h).confirmWebhook(time.Now(), true, false)
	var finish func()
	fe.aheadFn = func(_ int, _ int64, buf, dest []byte, fill func(int, bool, error)) (int, error) {
		if !redialPlaybackWaiting(testHash) {
			t.Error("synchronous demand missing")
		}
		fill(len(dest), false, nil)
		finish = func() { fill(len(buf), true, nil) }
		return len(dest), nil
	}
	readBytes(t, h, 128<<10, ramAt)
	if finish == nil {
		t.Fatal("no demand")
	}
	defer finish()
	checkNoRedialWaits(t)
	if redialPlaybackWaiting(testHash) {
		t.Fatal("detached fill qualified")
	}
}

func TestRedialWaitLateColdConfirmation(t *testing.T) {
	node, engine := useColdScan(t, true, 1)
	setReadRedial(true)
	h := openColdScan(t, node)
	engine.blockFn = func(_ int, off int64, p []byte) (int, error) {
		if h.fileID != 2 || redialPlaybackWaiting(testHash) {
			t.Error("wrong resolved file or unconfirmed demand qualified")
		}
		v, _ := app.playbackRegistry.Load(h.path)
		v.(*PlaybackState).confirmWebhook(time.Now(), true, false)
		if !redialPlaybackWaiting(testHash) {
			t.Error("late confirmation did not qualify cold demand")
		}
		fillPattern(p, off)
		return len(p), nil
	}
	readColdScan(t, h, 0, 128<<10)
	checkNoRedialWaits(t)
	if engine.demand.Load() != 1 || redialPlaybackWaiting(testHash) {
		t.Fatal("missing cold demand or wait outlived fetch")
	}
}

func TestRedialWaitTail(t *testing.T) {
	fe := useEngineReadPath(t)
	setReadRedial(true)
	h := ramHandle(t, "/test/tail.mkv", useDiskWarmup(t))
	h.usesWarmup = true
	h.lastOff = h.size - 16*mb
	redialSession(h).confirmWebhook(time.Now(), true, false)
	fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
		if !redialPlaybackWaiting(h.hash) {
			t.Error("synchronous tail demand missing")
		}
		fillPattern(p, off)
		return len(p), nil
	}
	readBytes(t, h, 4096, h.lastOff+4096)
	checkNoRedialWaits(t)
	if len(fe.blockCalls()) != 1 || redialPlaybackWaiting(h.hash) {
		t.Fatal("missing tail demand or wait outlived fetch")
	}
}

func TestRedialWaitSkipsSlotQueueAndSubtitle(t *testing.T) {
	fe := useEngineReadPath(t)
	synctest.Test(t, func(t *testing.T) {
		setReadRedial(true)
		h := ramHandle(t, "/test/reader.mkv", testHash)
		redialSession(h).confirmWebhook(time.Now(), true, false)
		masterDataSemaphore = make(chan struct{}, 1)
		masterDataSemaphore <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan syscall.Errno, 1)
		go func() {
			_, errno := h.readColdDemand(ctx, h.subtitleTarget(), make([]byte, 4), 0, true, false)
			done <- errno
		}()
		synctest.Wait()
		checkNoRedialWaits(t)
		cancel()
		if <-done != syscall.EINTR {
			t.Fatal("slot wait ignored cancellation")
		}
		<-masterDataSemaphore
		fe.blockFn = func(_ int, off int64, p []byte) (int, error) {
			checkNoRedialWaits(t)
			fillPattern(p, off)
			return len(p), nil
		}
		probe := subtitleProbe{ctx: t.Context(), h: h, hash: h.hash, fileID: h.fileID}
		if n, err := probe.ReadAt(make([]byte, 4), 2); n != 4 || err != nil || len(fe.blockCalls()) != 1 {
			t.Fatal("expected a subtitle metadata fetch")
		}
	})
}

func TestRedialWaitConfirmationBoundToSource(t *testing.T) {
	useEngineReadPath(t)
	setReadRedial(true)
	first := ramFileHandle(t, "/test/change.mkv", testHash, 1)
	ps := redialSession(first)
	ps.confirmWebhook(time.Now(), true, false)
	check := func(h *MkvHandle, want bool) {
		t.Helper()
		w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
		defer w.end()
		if !ps.GetStatus() || redialPlaybackWaiting(testHash) != want {
			t.Errorf("live playback state changed or wrong retry eligibility, want %t", want)
		}
	}
	// Normal opens reuse the path's PlaybackState, even between files.
	check(ramFileHandle(t, first.path, testHash, 1), true)
	check(ramFileHandle(t, first.path, testHash, 2), false)
	back := ramFileHandle(t, first.path, testHash, 1)
	check(back, false)
	ps.confirmWebhook(time.Now(), false, false)
	check(back, true)
}

func TestRedialWaitRequiresCurrentConfirmation(t *testing.T) {
	useEngineReadPath(t)
	setReadRedial(true)
	h := ramHandle(t, "/test/restore.mkv", testHash)
	h.openedAt = time.Now()
	ps := redialSession(h)
	ps.IsHealthy, ps.ConfirmedAt = true, h.openedAt.Add(-time.Hour)
	w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
	defer w.end()
	if redialPlaybackWaiting(testHash) {
		t.Error("restored health supplied confirmation")
	}
	ps.confirmWebhook(h.openedAt.Add(-time.Second), true, false)
	if redialPlaybackWaiting(testHash) {
		t.Error("delayed webhook for a predecessor supplied confirmation")
	}
	ps.confirmWebhook(time.Now(), false, false)
	if !redialPlaybackWaiting(testHash) {
		t.Error("fresh resume did not qualify")
	}
}

func TestRedialWaitUnresolvedColdConfirmation(t *testing.T) {
	node, _ := useColdScan(t, true, 1)
	setReadRedial(true)
	h := openColdScan(t, node)
	state, _ := app.playbackRegistry.Load(h.path)
	ps := state.(*PlaybackState)
	ps.confirmWebhook(time.Now(), true, false)
	if errno := h.prepareColdRead(t.Context(), 0, 4096); errno != 0 || h.fileID != 2 {
		t.Fatal("expected cold target correction")
	}
	w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
	defer w.end()
	if redialPlaybackWaiting(testHash) {
		t.Error("unresolved stub qualified a different resolved file")
	}
	ps.confirmWebhook(time.Now(), false, false)
	if !redialPlaybackWaiting(testHash) {
		t.Error("confirmation after resolution did not qualify")
	}
}

func TestRedialWaitSharedFetchFollower(t *testing.T) {
	fe := useEngineReadPath(t)
	setReadRedial(true)
	synctest.Test(t, func(t *testing.T) {
		const block = 128 << 10
		h := ramHandle(t, "/test/shared.mkv", testHash)
		h.state.Store(stateStreaming)
		redialSession(h).confirmWebhook(time.Now(), true, false)
		var fill func(int, bool, error)
		fe.aheadFn = func(_ int, _ int64, _, dest []byte, step func(int, bool, error)) (int, error) {
			fill = step
			step(block, false, nil)
			return len(dest), nil
		}
		readBytes(t, h, block, ramAt)
		defer func() { fill(2*block, true, nil) }()
		checkNoRedialWaits(t)
		// A waiter without a session at its first miss cannot adopt one
		// from a later poll.
		app.playbackRegistry.Delete(h.path)
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan syscall.Errno, 1)
		go func() {
			_, errno := h.Read(ctx, make([]byte, block), ramAt+block)
			result <- errno
		}()
		synctest.Wait()
		redialSession(h).confirmWebhook(time.Now(), true, false)
		time.Sleep(25 * time.Millisecond)
		synctest.Wait()
		checkNoRedialWaits(t)
		cancel()
		if <-result != syscall.EINTR {
			t.Fatal("follower ignored cancellation")
		}

		for _, interrupt := range []bool{true, false} {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan syscall.Errno, 1)
			go func() {
				_, errno := h.Read(ctx, make([]byte, block), ramAt+block)
				done <- errno
			}()
			synctest.Wait()
			if !redialPlaybackWaiting(testHash) {
				t.Error("foreground follower missing")
			}
			var want syscall.Errno
			if interrupt {
				cancel()
				want = syscall.EINTR
			} else {
				fill(2*block, false, nil)
			}
			if got := <-done; got != want || len(fe.aheadCalls()) != 1 {
				t.Errorf("shared fetch retry or wrong follower result, errno %v", got)
			}
			cancel()
			checkNoRedialWaits(t)
		}
	})
}

func TestRedialWaitEarlyConfirmation(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	useMarks(t, 7)
	setReadRedial(true)
	postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
	h := openColdScan(t, n)
	w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
	defer w.end()
	if !redialPlaybackWaiting(testHash) {
		t.Fatal("validated early start did not qualify its exact source")
	}
}

func TestRedialWaitOutOfOrderWebhook(t *testing.T) {
	useEngineReadPath(t)
	setReadRedial(true)
	h := ramHandle(t, "/test/out-of-order.mkv", testHash)
	h.openedAt = time.Now().Add(-time.Minute)
	ps := redialSession(h)
	w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
	defer w.end()
	old := time.Now().Add(-time.Second)
	ps.confirmWebhook(old, true, false)
	ps.mu.Lock()
	ps.IsStopped = true
	ps.mu.Unlock()
	ps.SetHealthy(false)
	ps.confirmWebhook(old, true, false)
	if !ps.GetStatus() || redialPlaybackWaiting(testHash) {
		t.Error("delayed start changed general semantics or revived retry after stop")
	}
	ps.confirmWebhook(time.Now(), false, false)
	ps.confirmWebhook(h.openedAt.Add(-time.Second), true, false)
	if !redialPlaybackWaiting(testHash) {
		t.Error("older receipt erased a valid newer retry proof")
	}
}

func TestRedialWaitColdResolutionAfterReceipt(t *testing.T) {
	node, _ := useColdScan(t, true, 1)
	setReadRedial(true)
	h := openColdScan(t, node)
	state, _ := app.playbackRegistry.Load(h.path)
	ps := state.(*PlaybackState)
	received := time.Now()
	if errno := h.prepareColdRead(t.Context(), 0, 4096); errno != 0 || h.fileID != 2 {
		t.Fatal("expected cold target correction")
	}
	w := h.beginRedialWait(t.Context(), h.subtitleTarget(), false)
	defer w.end()
	ps.confirmWebhook(received, true, false)
	if !ps.GetStatus() || redialPlaybackWaiting(testHash) {
		t.Error("confirmation predating cold resolution qualified the corrected file")
	}
	ps.confirmWebhook(time.Now(), false, false)
	if !redialPlaybackWaiting(testHash) {
		t.Error("fresh confirmation after cold resolution did not qualify")
	}
}
