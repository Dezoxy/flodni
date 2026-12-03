package daemon

import (
	"bytes"
	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/warmup"
	"testing"

	"github.com/anacrolix/torrent/metainfo"
)

// A read the pump's own Interrupt cut short (a seek) returns the bytes it had gathered with
// ErrInterrupted: native.NativeReader.ReadAt returns (total, err) from its refill loop,
// where an earlier readAtOnce delivered bytes and a later one saw the interrupt (a single
// readAtOnce returns 0 with it). A seek is not an invalidation, so the pump keeps them and
// still tells the error from no other: it stops, but the n bytes go to the RAM cache and
// the SSD. A read cut short by an invalidation returns (0, ErrInterrupted), which the
// native tests pin.
//
// The SSD half runs with the verification gate open (RangeVerified nil, as without a
// warmup_dir); with the gate wired, those bytes wait for their pieces like any other.
func TestPumpKeepsTheBytesOfASeekInterruptedRead(t *testing.T) {
	useEngineReadPath(t)
	hash := useDiskWarmup(t)
	oldVerified := warmup.RangeVerified
	warmup.RangeVerified = nil
	t.Cleanup(func() { warmup.RangeVerified = oldVerified })
	const (
		path  = "/test/pump-interrupted.mkv"
		chunk = 4 << 20
		got   = 1 << 20
	)
	h := engineHandle(path, 100*mb)
	h.hash, h.usesWarmup = hash, true
	h.state.Store(stateStreaming) // the warmup-zone skip is for fresh handles only
	rd := &fakeReader{readFn: func(_ int, p []byte, off int64) (int, error) {
		fillPattern(p[:got], off)
		return got, native.ErrInterrupted
	}}

	stop, next := h.nativePumpChunk(rd, 0, chunk, 0)
	if !stop || next != got {
		t.Fatalf("got (stop=%v, next=%d), want the pump to stop after the bytes it had", stop, next)
	}
	if !raCache.Covered(path, 0, got-1) {
		t.Fatal("the interrupted read's bytes were not cached")
	}
	if cached := raCache.Get(path, 0, got-1); !bytes.Equal(cached, wantPattern(got, 0)) {
		t.Error("the RAM copy differs from the bytes that were read")
	}
	waitUntil(t, "the head file", func() bool { return warmup.DiskWarmup.GetAvailableRange(hash, 3) >= got })
	onDisk := make([]byte, got)
	if n, _ := warmup.DiskWarmup.ReadAt(hash, 3, onDisk, 0); n != got || !bytes.Equal(onDisk, wantPattern(got, 0)) {
		t.Errorf("the SSD copy differs from the bytes that were read (n=%d)", n)
	}
}

// A read the invalidation ended returns nothing, so the pump caches nothing and retries
// the same chunk.
func TestPumpCachesNothingOfAnInvalidatedRead(t *testing.T) {
	useEngineReadPath(t)
	const (
		path  = "/test/pump-invalidated.mkv"
		chunk = 4 << 20
	)
	h := engineHandle(path, 100*mb)
	h.state.Store(stateStreaming)
	rd := &fakeReader{readFn: func(_ int, p []byte, off int64) (int, error) {
		fillPattern(p, off)
		return 0, native.ErrInterrupted // what NativeReader.ReadAt returns once invalidated
	}}

	stop, next := h.nativePumpChunk(rd, 0, chunk, 0)
	if !stop || next != 0 {
		t.Fatalf("got (stop=%v, next=%d), want a stop that keeps the offset for the retry", stop, next)
	}
	if raCache.Exists(path, 0) {
		t.Fatal("the invalidated read cached bytes")
	}
}

// After a hash failure drops the chunk's range, the pump's covered-skip finds nothing to
// skip: it reads the chunk again and what reaches the SSD is the fresh read, not the RAM
// copy that predates the failure. (RangeVerified true models the repaired piece, the case
// phase 1 showed leaking: TestPumpCoveredSkipFeedsRAMBytesToTheSSDToday.)
func TestPumpCoveredSkipFeedsNothingStaleAfterAHashFailure(t *testing.T) {
	useEngineReadPath(t)
	hash := useDiskWarmup(t)
	const (
		path  = "/test/pump-covered-stale.mkv"
		chunk = 4 << 20
		stale = 0xEE // a byte the engine would never serve for this file
	)
	oldVerified := warmup.RangeVerified
	warmup.RangeVerified = func(string, int, int64, int64) bool { return true } // the piece was repaired
	t.Cleanup(func() { warmup.RangeVerified = oldVerified })
	watchPath(t, path, hash, 3, 100*mb)
	stubSpans(t, func(string, int64, int64) []torr.FileSpan {
		return []torr.FileSpan{{FileID: 3, Lo: 0, Hi: chunk, Size: 100 * mb}}
	})
	timers := stubDropTimer(t)

	h := engineHandle(path, 100*mb)
	h.hash, h.usesWarmup = hash, true
	h.state.Store(stateStreaming)
	rd := &fakeReader{} // serves wantPattern: what the engine holds now
	raCache.Put(path, 0, chunk-1, bytes.Repeat([]byte{stale}, chunk))

	onPieceHashFailed(metainfo.NewHashFromHex(hash), 0, chunk)
	timers.discard() // the settle drop is not part of this test

	if raCache.Covered(path, 0, chunk-1) {
		t.Fatal("the RAM copy survived the hash failure")
	}
	if stop, next := h.nativePumpChunk(rd, 0, chunk, 0); stop || next != chunk {
		t.Fatalf("got (stop=%v, next=%d)", stop, next)
	}
	if n := len(rd.readCalls()); n != 1 {
		t.Fatalf("the pump read %d times, want one fresh read", n)
	}
	waitUntil(t, "the head file", func() bool { return warmup.DiskWarmup.GetAvailableRange(hash, 3) >= chunk })
	onDisk := make([]byte, chunk)
	if n, _ := warmup.DiskWarmup.ReadAt(hash, 3, onDisk, 0); n != chunk || !bytes.Equal(onDisk, wantPattern(chunk, 0)) {
		t.Errorf("the SSD does not hold the fresh bytes (n=%d first=%#x)", n, onDisk[0])
	}
}

// The residue: while the gate trusts the caller's bytes, a stale RAM copy handed over after
// a repair still lands on the SSD. The RAM drop is what closes this, not the gate; this test
// is the phase-1 characterization kept to show what the drop stands in for.
func TestPumpCoveredSkipFeedsRAMBytesToTheSSDToday(t *testing.T) {
	useEngineReadPath(t)
	hash := useDiskWarmup(t)
	const (
		path  = "/test/pump-covered-residue.mkv"
		chunk = 4 << 20
		stale = 0xEE
	)
	oldVerified := warmup.RangeVerified
	warmup.RangeVerified = func(string, int, int64, int64) bool { return true }
	t.Cleanup(func() { warmup.RangeVerified = oldVerified })

	h := engineHandle(path, 100*mb)
	h.hash, h.usesWarmup = hash, true
	h.state.Store(stateStreaming)
	rd := &fakeReader{}
	staleBytes := bytes.Repeat([]byte{stale}, chunk)
	raCache.Put(path, 0, chunk-1, staleBytes) // no drop in between

	if stop, next := h.nativePumpChunk(rd, 0, chunk, 0); stop || next != chunk {
		t.Fatalf("got (stop=%v, next=%d)", stop, next)
	}
	if n := len(rd.readCalls()); n != 0 {
		t.Fatalf("the pump read %d times: it no longer feeds the SSD from RAM, update this test", n)
	}
	waitUntil(t, "the head file", func() bool { return warmup.DiskWarmup.GetAvailableRange(hash, 3) >= chunk })
	onDisk := make([]byte, chunk)
	if n, _ := warmup.DiskWarmup.ReadAt(hash, 3, onDisk, 0); n != chunk || !bytes.Equal(onDisk, staleBytes) {
		t.Errorf("the SSD does not hold the RAM copy (n=%d first=%#x)", n, onDisk[0])
	}
}
