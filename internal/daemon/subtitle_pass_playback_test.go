package daemon

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestSubtitlePassBufferedReadKeepsPressureForSeekAndStall(t *testing.T) {
	_ = useEngineReadPath(t)
	const chunk = 4 << 20
	const read = 128 << 10
	h := engineHandle("/buffered/viewer.mkv", 256<<20)
	h.isPrimaryHandle.Store(true)
	h.seqRun.Store(primaryProofReads)
	atomic.StoreInt64(&h.lastOff, chunk)
	app.activeHandles.Store(h, struct{}{})
	pump := &NativePumpState{}
	app.activePumps.Store(h.path, pump)
	state := &PlaybackState{Hash: h.hash, IsHealthy: true}
	app.playbackRegistry.Store(h.path, state)
	t.Cleanup(func() {
		app.activePumps.Delete(h.path)
		app.activeHandles.Delete(h)
		app.playbackRegistry.Delete(h.path)
	})
	schedule := newSubtitlePassSchedule()
	schedule.peerPhase.Store(true)
	before := activeSubtitlePassSchedule.Swap(schedule)
	t.Cleanup(func() { activeSubtitlePassSchedule.CompareAndSwap(schedule, before) })
	for base := int64(chunk); base <= 2*chunk; base += chunk {
		raCache.Put(h.path, base, base+chunk-1, make([]byte, chunk))
	}
	if !subtitlePassSteadyPlayback() || !h.subtitlePassBuffered(chunk+read, read) ||
		!subtitlePassSourceInUse(h.hash) || !subtitlePassViewerOwnsSource(h.hash) {
		t.Fatal("confirmed buffered primary was not recognized")
	}
	if data, errno := h.Read(t.Context(), make([]byte, read), chunk+read); errno != 0 || data == nil || data.Size() != read {
		t.Fatalf("confirmed sequential cache read: result=%v, errno=%v", data, errno)
	}
	if schedule.urgent.last.Load() != 0 || schedule.urgent.count.Load() != 0 {
		t.Fatal("buffered sequential read raised foreground pressure")
	}
	if h.subtitlePassBuffered(2*chunk, read) {
		t.Fatal("buffered but nonsequential seek was admitted")
	}
	atomic.StoreInt64(&h.lastOff, 3*chunk-read)
	if subtitlePassSteadyPlayback() || h.subtitlePassBuffered(3*chunk, read) {
		t.Fatal("insufficient contiguous cache lead was admitted")
	}
	atomic.StoreInt64(&h.lastOff, chunk)
	pump.interruptPending.Store(true)
	if subtitlePassSteadyPlayback() || h.subtitlePassBuffered(chunk+read, read) {
		t.Fatal("pending seek or stall revival was admitted")
	}
	pump.interruptPending.Store(false)
	started := time.Now().Add(-subtitlePassSlowRead)
	fuseReadsInFlight.Store(&started, struct{}{})
	if subtitlePassSteadyPlayback() {
		t.Error("slow foreground FUSE request was admitted")
	}
	fuseReadsInFlight.Delete(&started)

	state.mu.Lock()
	state.IsHealthy = false
	state.mu.Unlock()
	if subtitlePassSteadyPlayback() || subtitlePassViewerOwnsSource(h.hash) {
		t.Fatal("unconfirmed pump was treated as safe playback")
	}
}
