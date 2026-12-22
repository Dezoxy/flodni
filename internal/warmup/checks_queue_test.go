package warmup

import (
	"bytes"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// A checked queue with no worker until the test explicitly drains it.
func manualCheckedQueue(dir string, capacity int) *DiskWarmupCache {
	return &DiskWarmupCache{dir: dir, indexDir: dir, verifyBlocks: true, writeCh: make(chan warmupWrite, capacity)}
}

// Simulate a busy writer. Admission must neither consult the engine nor
// allocate media buffers on the caller's path, even when the queue is full.
func TestChecksQueueAdmission(t *testing.T) {
	for _, tail := range []bool{false, true} {
		dir := indexCache(t, t.TempDir()).dir
		d := manualCheckedQueue(dir, 1)
		var calls atomic.Int64
		RangeVerified = func(string, int, int64, int64) bool { calls.Add(1); return true }
		d.readSizedVerified = func(string, int, int64, int64, []byte) bool { calls.Add(1); return true }
		key := writeChecksKey
		write := func(data []byte) {
			if tail {
				d.WriteTail(key.Hash, key.FileIdx, data, 0, mb)
			} else {
				d.WriteSizedChunk(key.Hash, key.FileIdx, data, 0, mb)
			}
		}
		drops := writeQueueDrops.Load()
		buf := make([]byte, mb)
		write(buf)
		write(buf)
		wantDrops := int64(1)
		if tail {
			wantDrops = 0
		}
		if calls.Load() != 0 || len(d.writeCh) != 1 || writeQueueDrops.Load() != drops+wantDrops {
			t.Fatalf("tail=%t, foreground callbacks=%d, pending=%d, drops=%d", tail, calls.Load(), len(d.writeCh), writeQueueDrops.Load()-drops)
		}
		w := <-d.writeCh
		if w.buf != nil {
			t.Fatal("retained a media buffer")
		}
		d.writeCh <- w
		d.RemoveHash(key.Hash)
		close(d.writeCh)
		d.writeWorker()
		if calls.Load() != 0 || exists(d.filePath(key.Hash, 1)) || exists(d.tailPath(key.Hash, 1)) {
			t.Fatal("removed job reached engine or disk")
		}
	}
}

func TestChecksQueueHeldTailLock(t *testing.T) {
	d := indexCache(t, t.TempDir())
	d.verifyBlocks = true
	key := writeChecksKey
	copied := make(chan struct{})
	RangeVerified = func(string, int, int64, int64) bool { return true }
	d.readSizedVerified = func(_ string, _ int, _ int64, _ int64, dst []byte) bool {
		clear(dst)
		dst[0] = 42
		close(copied)
		return true
	}
	buf := bytes.Repeat([]byte{9}, int(mb))
	returned := make(chan struct{})
	d.tailMu.Lock()
	go func() { d.WriteTail(key.Hash, key.FileIdx, buf, 0, mb); close(returned) }()
	select {
	case <-copied:
	case <-time.After(3 * time.Second):
		d.tailMu.Unlock()
		t.Fatal("no resident copy attempted")
	}
	select {
	case <-returned:
		clear(buf)
	case <-time.After(time.Second):
		d.tailMu.Unlock()
		select {
		case <-returned:
		case <-time.After(time.Second):
			t.Fatal("foreground writer still blocked after unlocking")
		}
		t.Fatal("foreground writer blocked on tailMu")
	}
	d.tailMu.Unlock()
	path := d.tailPath(key.Hash, key.FileIdx)
	waitFor(t, "tail proof", func() bool { return exists(path + checksSuffix) })
	got, err := os.ReadFile(path)
	if err != nil || len(got) != len(buf) || got[0] != 42 || got[1] != 0 {
		t.Fatal("did not use the verified copy")
	}
}

func TestChecksQueueDeferred(t *testing.T) {
	for _, mode := range []string{"ready", "removed", "replaced", "full"} {
		t.Run(mode, func(t *testing.T) {
			d := manualCheckedQueue(indexCache(t, t.TempDir()).dir, 1)
			key := writeChecksKey
			prevPoll, prevRequest := verifyPollInterval, RequestPieces
			defer func() { verifyPollInterval, RequestPieces = prevPoll, prevRequest }()
			verifyPollInterval = time.Millisecond
			entered, resume := make(chan struct{}, 2), make(chan struct{})
			RequestPieces = func(string, int, int64, int64) { entered <- struct{}{}; <-resume }
			var checks, copies atomic.Int64
			RangeVerified = func(string, int, int64, int64) bool {
				checks.Add(1)
				select {
				case <-resume:
					return true
				default:
					return false
				}
			}
			d.readSizedVerified = func(_ string, _ int, _ int64, _ int64, b []byte) bool {
				copies.Add(1)
				clear(b)
				b[0] = 42
				return true
			}
			raw := make([]byte, mb)
			d.WriteTail(key.Hash, 1, raw, 0, mb)
			if len(d.writeCh) != 1 {
				t.Fatal("no admitted write")
			}
			d.processCheckedWrite(<-d.writeCh)
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(resume)
				t.Fatal("no deferred waiter")
			}
			switch mode {
			case "removed", "replaced":
				d.RemoveHash(key.Hash)
				if mode == "replaced" {
					// Queue the same range before the old waiter exits.
					d.WriteTail(key.Hash, 1, raw, 0, mb)
					if len(d.writeCh) != 1 {
						close(resume)
						t.Fatal("replacement not admitted")
					}
					d.processCheckedWrite(<-d.writeCh)
				}
			case "full":
				d.WriteTail(key.Hash, 2, raw, 0, mb)
			}
			close(resume)
			waitFor(t, "verification waiter completion", func() bool {
				pending := false
				d.pendingVerify.Range(func(_, _ any) bool { pending = true; return false })
				return !pending
			})
			if copies.Load() != 0 {
				t.Fatal("waiter performed the copy itself")
			}
			if mode == "removed" {
				if checks.Load() != 1 || len(d.writeCh) != 0 {
					t.Fatal("stale waiter checked or requeued")
				}
				return
			}
			if len(d.writeCh) != 1 {
				t.Fatal("wrong number of admitted writes")
			}
			w := <-d.writeCh
			if mode == "full" {
				if w.fileID != 2 || w.ready {
					t.Fatal("waiter displaced queued work")
				}
				return
			}
			if mode == "replaced" && (checks.Load() != 3 || w.gen != d.writeGeneration()) {
				t.Fatal("expected only the replacement to poll")
			}
			if !w.ready || !w.tail || w.buf != nil {
				t.Fatal("unexpected deferred metadata")
			}
			d.processCheckedWrite(w)
			if copies.Load() != 1 || !exists(d.tailPath(key.Hash, 1)+checksSuffix) {
				t.Fatal("no durable tail after deferred verification")
			}
		})
	}
}
