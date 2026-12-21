package warmup

import (
	"strings"
	"testing"
	"time"
)

func TestSharedQuotaProtectedReclaim(t *testing.T) {
	d := evictEnv(t)
	d.allocation = testAllocationGuard(t, d.dir, quota)
	oldOpen := IsOpen
	t.Cleanup(func() { IsOpen = oldOpen })
	path := func(id int) string { return d.filePath(strings.Repeat("a", 40), id) }
	for id := 1; id <= 5; id++ {
		sparseFile(t, path(id), mb, time.Duration(6-id)*time.Hour)
	}
	setTotal(d, 5*mb)
	if !d.SetSharedQuota(2*quota, false, nil) || d.QuotaBytes() != 2*quota {
		t.Fatal("could not grow guarded cache")
	}
	protect := func(k FileKey) bool { return k.FileIdx == 3 }
	if d.SetSharedQuota(4*mb, true, protect) {
		t.Fatal("reclaimed without playback hooks")
	}
	IsOpen = func(k FileKey) bool { return k.FileIdx == 1 }
	IsPlayed = func(k FileKey) bool { return k.FileIdx == 2 }
	if d.SetSharedQuota(4*mb, false, protect) || d.SetSharedQuota(4*mb, true, nil) ||
		d.SetSharedQuota(2*mb, true, protect) || d.TrackedBytes() != 5*mb || d.QuotaBytes() != 2*quota {
		t.Fatal("unsafe or partial shrink")
	}

	var evicted []Eviction
	OnEvicted = func(e []Eviction) {
		d.mu.Lock()
		d.tailMu.Lock()
		evicted = append(evicted, e...)
		d.tailMu.Unlock()
		d.mu.Unlock()
	}
	catchup := CounterStats().CatchupEvictions
	if !d.SetSharedQuota(4*mb, true, protect) || d.QuotaBytes() != 4*mb || d.TrackedBytes() != 4*mb {
		t.Fatal("failed to reclaim exactly one window")
	}
	if len(evicted) != 1 || evicted[0].Trigger != TriggerSharedReclaim || evicted[0].Key.FileIdx != 4 ||
		CounterStats().CatchupEvictions != catchup {
		t.Fatalf("wrong victim or trigger: %+v", evicted)
	}
	for id := 1; id <= 5; id++ {
		if exists(path(id)) != (id != 4) {
			t.Fatalf("unexpected state of head %d", id)
		}
	}
	d.mu.Lock()
	_, room := d.enforceQuotaLocked(mb, evictOpts{policy: EvictNone})
	d.mu.Unlock()
	if room {
		t.Fatal("admission ignored the smaller shared limit")
	}
}

func TestSharedQuotaGuardAndDelayedAllocation(t *testing.T) {
	d := evictEnv(t)
	if d.SetSharedQuota(2*quota, false, nil) {
		t.Fatal("accepted a loan without an allocation guard")
	}
	d.allocation = testAllocationGuard(t, d.dir, quota)
	if d.SetSharedQuota(0, false, nil) || d.SetSharedQuota(200*quota, false, nil) {
		t.Fatal("accepted invalid quota")
	}
	head := d.filePath(strings.Repeat("b", 40), 1)
	sparseFile(t, head, 2*mb, time.Hour)
	d.markAllocationPending(head)
	if d.SetSharedQuota(mb, false, nil) || d.TrackedBytes() != 2*mb || d.QuotaBytes() != quota {
		t.Fatal("lent space still in use by delayed writes")
	}
	if !d.SetSharedQuota(3*mb, false, nil) {
		t.Fatal("refused an unused loan")
	}
	setTotal(d, 6*mb)
	if !d.SetSharedQuota(4*mb, false, nil) || d.TrackedBytes() != 6*mb {
		t.Fatal("refused a partial loan restoration")
	}
	if err := d.allocation.Close(); err != nil {
		t.Fatal(err)
	}
	if d.SetSharedQuota(5*mb, false, nil) || d.QuotaBytes() != 4*mb {
		t.Fatal("changed limit with unavailable guard")
	}
}

func TestSharedQuotaRefusesShrinkDuringFetch(t *testing.T) {
	d := fillEnv(t, newSwarm(fillFile).allArrive())
	d.allocation = testAllocationGuard(t, d.dir, quota)
	fetching, resume := make(chan struct{}), make(chan struct{})
	fetch := TailFetch
	first := true
	TailFetch = func(hash string, id int, off int64, buf []byte) (int, error) {
		if first {
			first = false
			close(fetching)
			<-resume
		}
		return fetch(hash, id, off, buf)
	}
	done := make(chan error, 1)
	go func() {
		_, err := d.FillWindows(fillReq())
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("fill ended before fetch: %v", err)
	case <-fetching:
	}
	// The first fetch has no tracked bytes yet, but admission promised both
	// windows. Growing is still safe while the fetch is in progress.
	if d.SetSharedQuota(mb, false, nil) || d.SetSharedQuota(mb, true, nil) {
		t.Error("lent already-admitted window space")
	}
	if !d.SetSharedQuota(2*quota, false, nil) {
		t.Error("refused expansion during fill")
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !d.SetSharedQuota(16*mb, false, nil) {
		t.Fatal("finished fill still blocks lending")
	}
}
