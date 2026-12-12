package warmup

import (
	"bytes"
	"testing"
	"time"
)

func TestReapCannotRestoreReplacedTail(t *testing.T) {
	const size = 3 * tailPage
	s := newSwarm(size).allArrive()
	d := fillEnv(t, s)
	FileSize, TailWarmupSize = tailPage, 2*tailPage
	path := d.tailPath(fillKey.Hash, fillKey.FileIdx)
	d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[2*tailPage:], 2*tailPage, size)

	// Pause the old reaper immediately after it detached a handle a reader
	// just refreshed. The first page in the old tail is still a sparse hole.
	v, ok := d.handles.LoadAndDelete(path)
	if !ok {
		t.Fatal("missing original tail")
	}
	old := v.(*cachedHandle)
	defer func() { _ = old.f.Close() }()
	cutoff := old.lastUsedNano.Load() - 1
	buf := make([]byte, tailPage)
	if n, err := old.f.ReadAt(buf, 0); err != nil || n != len(buf) || !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatalf("expected a full page of zeros in the old tail, n=%d err=%v", n, err)
	}

	req := fillReq()
	req.FileSize, req.Trigger = size, TriggerCatchup
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
	d.reapHandle(path, old, cutoff)
	n, err := d.ReadTail(fillKey.Hash, fillKey.FileIdx, buf, tailPage, size)
	if err != nil || n != len(buf) || !bytes.Equal(buf, s.data[tailPage:2*tailPage]) {
		t.Fatalf("read from replaced tail n=%d err=%v first=%x, want %x", n, err, buf[:4], s.data[tailPage:tailPage+4])
	}

	// A stale Range candidate that still looks idle must also leave the
	// new handle in place, even if it is now idle too.
	replacement, ok := d.handles.Load(path)
	if !ok || replacement == old {
		t.Fatal("replacement handle missing")
	}
	old.lastUsedNano.Store(0)
	replacement.(*cachedHandle).lastUsedNano.Store(0)
	d.reapHandle(path, old, cutoff)
	if got, _ := d.handles.Load(path); got != replacement || replacement.(*cachedHandle).closed.Load() {
		t.Fatal("stale idle candidate removed the replacement")
	}
}

func TestReapKeepsRefreshedHandle(t *testing.T) {
	d := indexCache(t, t.TempDir())
	headWithData(t, d, 1)
	path := d.filePath("h", 1)
	ch, err := d.getHandle(path)
	if err != nil {
		t.Fatal(err)
	}
	ch.lastUsedNano.Store(0)
	cutoff := time.Now().Add(-time.Minute).UnixNano()
	if _, err := d.getHandle(path); err != nil {
		t.Fatal(err)
	}
	d.reapHandle(path, ch, cutoff)
	if got, _ := d.handles.Load(path); got != ch || ch.closed.Load() {
		t.Fatal("reaped the refreshed handle")
	}

	ch.lastUsedNano.Store(0)
	d.reapIdle(time.Minute)
	if _, ok := d.handles.Load(path); ok || !ch.closed.Load() {
		t.Fatal("idle handle survived the next pass")
	}
}
