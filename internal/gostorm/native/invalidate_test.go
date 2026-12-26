package native

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockedRead starts a ReadAt of size bytes at off on a reader whose stream delivers `have`
// bytes and then stalls, and returns the reader and the channel its result arrives on. The
// stream is released by the returned func.
func blockedRead(t *testing.T, hash string, fileID int, off int64, size, have int) (*NativeReader, <-chan readResult, func()) {
	t.Helper()
	old := startStreamFn
	t.Cleanup(func() { startStreamFn = old })
	release := make(chan struct{})
	delivered := make(chan struct{})
	var once sync.Once
	startStreamFn = fakeStartStream(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, have))
		once.Do(func() { close(delivered) })
		<-release
	})
	r := &NativeReader{hash: hash, fileID: fileID}
	// Close waits for a read that still holds the reader, and a stalled stream would hold it
	// for ever: release comes first (cleanups run last in, first out), also when a test fails.
	t.Cleanup(func() { _ = r.Close() })
	var releaseOnce sync.Once
	releaseStream := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseStream)
	out := make(chan readResult, 1)
	go func() {
		n, err := r.ReadAt(make([]byte, size), off)
		out <- readResult{n, err}
	}()
	select {
	case <-delivered:
	case <-time.After(2 * time.Second):
		t.Fatal("the stream never delivered its bytes")
	}
	// io.Pipe is synchronous. The write finished only after ReadFull took the bytes.
	return r, out, releaseStream
}

type readResult struct {
	n   int
	err error
}

func awaitRead(t *testing.T, out <-chan readResult) readResult {
	t.Helper()
	select {
	case res := <-out:
		return res
	case <-time.After(2 * time.Second):
		t.Fatal("ReadAt is still blocked")
		return readResult{}
	}
}

func stillBlocked(out <-chan readResult) bool {
	select {
	case <-out:
		return false
	case <-time.After(100 * time.Millisecond):
		return true
	}
}

// Invalidate stops a read of the failed range, and the read hands back nothing: the bytes
// it had gathered came from the piece that failed its hash.
func TestInvalidateEndsAnOverlappingReadWithNothing(t *testing.T) {
	r, out, release := blockedRead(t, "abcd", 2, 1<<20, 4096, 100)
	defer release()

	if !r.Invalidate("ABCD", 2, (1<<20)+2048, (1<<20)+8192) { // hash case does not matter
		t.Fatal("Invalidate found no overlapping read")
	}
	if res := awaitRead(t, out); res.n != 0 || !errors.Is(res.err, ErrInterrupted) {
		t.Fatalf("ReadAt = (%d, %v), want (0, ErrInterrupted) although 100 bytes had arrived", res.n, res.err)
	}
}

func TestInvalidateLeavesAReaderOfAnotherFileOrRangeAlone(t *testing.T) {
	r, out, release := blockedRead(t, "abcd", 2, 1<<20, 4096, 100)
	defer release()

	for _, tc := range []struct {
		name     string
		hash     string
		fileID   int
		off, end int64
	}{
		{"another torrent", "ffff", 2, 1 << 20, 2 << 20},
		{"another file", "abcd", 3, 1 << 20, 2 << 20},
		{"a range far before", "abcd", 2, 0, 1 << 10},
		{"a range far after", "abcd", 2, 100 << 20, 101 << 20},
		{"a range ending where the read starts", "abcd", 2, 0, 1 << 20},
		{"an empty range", "abcd", 2, 1<<20 + 5, 1<<20 + 5},
	} {
		if r.Invalidate(tc.hash, tc.fileID, tc.off, tc.end) {
			t.Errorf("%s: Invalidate reported a hit", tc.name)
		}
	}
	if !stillBlocked(out) {
		t.Fatal("a read was interrupted by an Invalidate that did not concern it")
	}
}

// The slack past the read: the stream has already pulled bytes of the next blocks through
// its copy buffer, and a piece that fails just ahead must reset it too.
func TestInvalidateReachesTheStreamReadAheadPastTheRead(t *testing.T) {
	r, out, release := blockedRead(t, "abcd", 2, 0, 4096, 100)
	defer release()
	if !r.Invalidate("abcd", 2, 4096+(streamAheadSlack/2), 4096+streamAheadSlack) {
		t.Fatal("a failed range inside the read-ahead slack was ignored")
	}
	if res := awaitRead(t, out); res.n != 0 || !errors.Is(res.err, ErrInterrupted) {
		t.Fatalf("ReadAt = (%d, %v)", res.n, res.err)
	}
	// ...but not past it.
	r2, out2, release2 := blockedRead(t, "abcd", 2, 0, 4096, 100)
	defer release2()
	if r2.Invalidate("abcd", 2, 4096+2*streamAheadSlack, 4096+3*streamAheadSlack) {
		t.Fatal("a failed range far beyond the read-ahead slack was taken for a hit")
	}
	if !stillBlocked(out2) {
		t.Fatal("the read was interrupted")
	}
}

// A seek can arrive after the last pre-open check but before the new pipe is visible.
// The new stream delivers nothing, so only the reader can break the wait.
func TestInterruptDuringHardSeekOpen(t *testing.T) {
	for _, tc := range []struct {
		name       string
		invalidate bool
		openErr    error
	}{
		{name: "seek"},
		{name: "invalidation", invalidate: true},
		{name: "failed open", openErr: errors.New("open failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := startStreamFn
			t.Cleanup(func() { startStreamFn = old })
			r := &NativeReader{hash: "abcd", fileID: 2}
			defer r.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			startStreamFn = func(r *NativeReader, off int64) error {
				if tc.invalidate {
					r.Invalidate(r.hash, r.fileID, off, off+1)
				} else {
					r.Interrupt()
				}
				if tc.openErr != nil {
					return tc.openErr
				}
				r.cancelFunc = cancel
				return fakeStartStream(func(http.ResponseWriter) { <-ctx.Done() })(r, off)
			}

			res := readWithin(t, r, 0)
			if res.n != 0 || !errors.Is(res.err, ErrInterrupted) {
				t.Errorf("ReadAt = (%d, %v), want (0, ErrInterrupted)", res.n, res.err)
			}
			if tc.openErr == nil && ctx.Err() == nil {
				t.Error("interrupted stream still running")
			}
			checkFreshReadAfterInterrupt(t, r)
		})
	}
}

// Close cannot see the writer until the opener publishes it, and cannot
// acquire mu until ReadAt returns. The new stream stalls until cancelled.
func TestCloseDuringHardSeekOpen(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(*NativeReader)
		want error
	}{
		{"close", nil, io.ErrClosedPipe},
		{"seek", (*NativeReader).Interrupt, ErrInterrupted},
		{"invalidation", func(r *NativeReader) { r.Invalidate(r.hash, r.fileID, 0, 1) }, ErrInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := startStreamFn
			t.Cleanup(func() { startStreamFn = old })
			r := &NativeReader{hash: "abcd", fileID: 2}
			defer r.Close()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			closed := make(chan error, 1)
			startStreamFn = func(r *NativeReader, off int64) error {
				go func() { closed <- r.Close() }()
				// Wait for Close to start, without assuming when it gets scheduled.
				for !r.closed.Load() && ctx.Err() == nil {
					runtime.Gosched()
				}
				if tc.act != nil {
					tc.act(r)
				}
				r.cancelFunc = cancel
				return fakeStartStream(func(http.ResponseWriter) { <-ctx.Done() })(r, off)
			}
			res := readWithin(t, r, 0)
			if res.n != 0 || !errors.Is(res.err, tc.want) {
				t.Errorf("ReadAt = (%d, %v), want (0, %v)", res.n, res.err, tc.want)
			}
			select {
			case err := <-closed:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("Close still blocked after ReadAt")
			}
			if ctx.Err() == nil || r.pipeReaderAtomic.Load() != nil || r.pipeWriterAtomic.Load() != nil {
				t.Error("Close left a replacement stream running")
			}
			if res := readWithin(t, r, 0); res.n != 0 || !errors.Is(res.err, io.ErrClosedPipe) {
				t.Errorf("next ReadAt = (%d, %v), want (0, ErrClosedPipe)", res.n, res.err)
			}
		})
	}
}

// A seek keeps any bytes gathered before the pipe closed. Invalidation discards them.
func TestPlainInterruptStillReturnsTheGatheredBytes(t *testing.T) {
	for _, have := range []int{0, 100} {
		r, out, release := blockedRead(t, "abcd", 2, 0, 4096, have)
		r.Interrupt()
		res := awaitRead(t, out)
		release()
		if res.n != have || !errors.Is(res.err, ErrInterrupted) {
			t.Errorf("ReadAt = (%d, %v), want (%d, ErrInterrupted)", res.n, res.err, have)
		}
		checkFreshReadAfterInterrupt(t, r)
	}
}

func checkFreshReadAfterInterrupt(t *testing.T, r *NativeReader) {
	t.Helper()
	if r.pipeReaderAtomic.Load() != nil || r.pipeWriterAtomic.Load() != nil {
		t.Error("interrupted stream still published")
	}
	startStreamFn = fakeStartStream(func(w http.ResponseWriter) {
		_, _ = w.Write(make([]byte, 64))
	})
	if res := readWithin(t, r, 0); res.n != 64 || res.err != nil {
		t.Errorf("next ReadAt = (%d, %v), want (64, nil)", res.n, res.err)
	}
}

// An Invalidate with no read in flight must not condemn the next read.
func TestInvalidateWithNoReadInFlightLeavesNoFlagBehind(t *testing.T) {
	old := startStreamFn
	t.Cleanup(func() { startStreamFn = old })
	startStreamFn = fakeStartStream(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, 64))
	})
	r := &NativeReader{hash: "abcd", fileID: 2}
	defer r.Close()

	if r.Invalidate("abcd", 2, 0, 1<<30) {
		t.Fatal("Invalidate hit a reader that is not reading")
	}
	if n, err := r.ReadAt(make([]byte, 64), 0); n != 64 || err != nil {
		t.Fatalf("ReadAt = (%d, %v), want a clean read", n, err)
	}
	// And after a read that was invalidated, the next one is clean again.
	r2, out, release := blockedRead(t, "abcd", 2, 0, 4096, 10)
	r2.Invalidate("abcd", 2, 0, 4096)
	awaitRead(t, out)
	release()
	startStreamFn = fakeStartStream(func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, 64))
	})
	if n, err := r2.ReadAt(make([]byte, 64), 0); n != 64 || err != nil {
		t.Fatalf("the read after an invalidated one = (%d, %v)", n, err)
	}
}

// idleStream is a reader that has read 64 bytes of a stream holding 128 more, and sits idle.
// starts counts the streams opened: a reader that carries on reads the open one, a reader
// that was told its stream is stale opens another.
func idleStream(t *testing.T) (r *NativeReader, starts *atomic.Int32) {
	t.Helper()
	old := startStreamFn
	t.Cleanup(func() { startStreamFn = old })
	starts = new(atomic.Int32)
	release := make(chan struct{})
	var releaseOnce sync.Once
	startStreamFn = fakeStartStream(func(w http.ResponseWriter) {
		starts.Add(1)
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(make([]byte, 128))
		<-release
	})
	r = &NativeReader{hash: "abcd", fileID: 2}
	t.Cleanup(func() { _ = r.Close() })
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	if n, err := r.ReadAt(make([]byte, 64), 0); n != 64 || err != nil {
		t.Fatalf("setup: ReadAt = (%d, %v)", n, err)
	}
	if starts.Load() != 1 {
		t.Fatalf("setup: %d streams", starts.Load())
	}
	return r, starts
}

func readWithin(t *testing.T, r *NativeReader, off int64) readResult {
	t.Helper()
	out := make(chan readResult, 1)
	go func() {
		n, err := r.ReadAt(make([]byte, 64), off)
		out <- readResult{n, err}
	}()
	select {
	case res := <-out:
		return res
	case <-time.After(time.Second):
		t.Fatal("ReadAt is blocked on the old stream")
		return readResult{}
	}
}

// With no read in flight the stream still holds bytes it pulled ahead of the reader. A piece
// that fails there makes them bad: the next read must come from a fresh connection, and is
// an ordinary read, not an ErrInterrupted.
func TestInvalidateOfTheReadAheadOfAnIdleStreamResetsItForTheNextRead(t *testing.T) {
	r, starts := idleStream(t)

	if r.Invalidate("abcd", 2, 64+100, 64+4096) { // just past where the last read ended
		t.Fatal("no read was in flight: nothing was ended")
	}
	res := readWithin(t, r, 64)
	if res.n != 64 || res.err != nil {
		t.Fatalf("the next ReadAt = (%d, %v), want a plain read", res.n, res.err)
	}
	if starts.Load() != 2 {
		t.Fatalf("%d streams opened, want a fresh one for the read after the invalidation", starts.Load())
	}
}

func TestInvalidateFarFromAnIdleStreamLeavesItAlone(t *testing.T) {
	r, starts := idleStream(t)
	for _, tc := range []struct {
		hash     string
		fileID   int
		off, end int64
	}{
		{"abcd", 2, 0, 64}, // behind the read
		{"abcd", 2, 64 + 2*streamAheadSlack, 64 + 3*streamAheadSlack}, // beyond the slack
		{"abcd", 3, 64, 4096}, // another file
		{"ffff", 2, 64, 4096}, // another torrent
	} {
		r.Invalidate(tc.hash, tc.fileID, tc.off, tc.end)
	}
	if res := readWithin(t, r, 64); res.n != 64 || res.err != nil {
		t.Fatalf("the next ReadAt = (%d, %v)", res.n, res.err)
	}
	if starts.Load() != 1 {
		t.Fatalf("%d streams opened: an Invalidate that did not concern the stream reset it", starts.Load())
	}
}

// The mark is for one read: the one after it carries on from the fresh stream.
func TestStaleMarkIsConsumedByTheNextRead(t *testing.T) {
	r, starts := idleStream(t)
	r.Invalidate("abcd", 2, 64, 4096)
	if res := readWithin(t, r, 64); res.n != 64 || res.err != nil {
		t.Fatalf("first read after: (%d, %v)", res.n, res.err)
	}
	if res := readWithin(t, r, 128); res.n != 64 || res.err != nil {
		t.Fatalf("second read after: (%d, %v)", res.n, res.err)
	}
	if starts.Load() != 2 {
		t.Fatalf("%d streams opened, want exactly one fresh one", starts.Load())
	}
}
