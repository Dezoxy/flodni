package warmup

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestCatchupSerializesUnlinkWithProtectionPublication(t *testing.T) {
	d := evictEnv(t)
	victim := FileKey{Hash: strings.Repeat("a", 40), FileIdx: 1}
	path := d.filePath(victim.Hash, victim.FileIdx)
	sparseFile(t, path, quota, time.Hour)
	setTotal(d, quota)

	published := make(chan struct{})
	played := false
	var existedWhenPublished bool
	checks := 0
	IsPlayed = func(k FileKey) bool {
		checks++
		value := played
		if checks == 2 {
			unguarded := evictionProtectionMu.TryLock()
			if unguarded {
				evictionProtectionMu.Unlock()
			}
			go UpdateEvictionProtection(func() {
				played = true
				existedWhenPublished = exists(path)
				close(published)
			})
			if unguarded {
				// With no gate, model a publisher that completes after the
				// final read, before the victim check returns its stale value.
				<-published
				t.Error("final protection read ran outside the eviction gate")
			}
		}
		return value
	}

	d.mu.Lock()
	evictions, room := d.enforceQuotaLocked(mb, evictOpts{trigger: TriggerCatchup, policy: EvictNeverPlayed})
	d.mu.Unlock()
	if checks != 2 || !room || len(evictions) != 1 {
		t.Fatalf("eviction: protection checks=%d room=%t evictions=%v", checks, room, evictions)
	}
	<-published
	if existedWhenPublished {
		t.Fatal("play was published before unlink")
	}
}

func TestCatchupMakesNoPartialEvictionWhenProtectionChanges(t *testing.T) {
	d := evictEnv(t)
	oldest, newest, held := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	oldestPath, newestPath := d.filePath(oldest, 1), d.filePath(newest, 1)
	sparseFile(t, oldestPath, 8*mb, 3*time.Hour)
	sparseFile(t, newestPath, 8*mb, 2*time.Hour)
	sparseFile(t, d.filePath(held, 1), quota-16*mb, time.Hour)
	setTotal(d, quota)
	newlyProtected := false
	protect := func(k FileKey) bool {
		if k.Hash == newest && !newlyProtected {
			// Publish the new protection just after the scan first saw this
			// victim as eligible. The final plan then has only 8 MiB to offer.
			published := make(chan struct{})
			go UpdateEvictionProtection(func() {
				newlyProtected = true
				close(published)
			})
			<-published
			return false
		}
		return k.Hash == held || (k.Hash == newest && newlyProtected)
	}

	d.mu.Lock()
	evictions, room := d.enforceQuotaLocked(14*mb, evictOpts{trigger: TriggerCatchup, policy: EvictNeverPlayed, protect: protect})
	d.mu.Unlock()
	if room || len(evictions) != 0 || !exists(oldestPath) || !exists(newestPath) || d.TrackedBytes() != quota {
		t.Fatalf("eviction: room=%t evictions=%v tracked=%d", room, evictions, d.TrackedBytes())
	}
}

func TestCatchupDoesNotTreatLookalikeAsCanonicalTail(t *testing.T) {
	d := evictEnv(t)
	hash, held := strings.Repeat("a", 40), strings.Repeat("b", 40)
	head, tail := d.filePath(hash, 1), d.tailPath(hash, 1)
	lookalike := head + tailSuffix
	sparseFile(t, head, 3*mb, 3*time.Hour)
	sparseFile(t, tail, 5*mb, 3*time.Hour)
	sparseFile(t, lookalike, 7*mb, 2*time.Hour)
	heldPath := d.filePath(held, 1)
	sparseFile(t, heldPath, quota-15*mb, time.Hour)
	setTotal(d, quota)
	opts := evictOpts{trigger: TriggerCatchup, policy: EvictNeverPlayed,
		protect: func(k FileKey) bool { return k.Hash == held }}

	d.mu.Lock()
	evictions, room := d.enforceQuotaLocked(9*mb, opts)
	d.mu.Unlock()
	if room || len(evictions) != 0 || !exists(head) || !exists(tail) || !exists(lookalike) || d.TrackedBytes() != quota {
		t.Fatalf("room check with lookalike: room=%t evictions=%v tracked=%d", room, evictions, d.TrackedBytes())
	}

	d.mu.Lock()
	evictions, room = d.enforceQuotaLocked(8*mb, opts)
	d.mu.Unlock()
	if !room || len(evictions) != 1 || evictions[0].HeadBytes != 3*mb || evictions[0].TailBytes != 5*mb ||
		exists(head) || exists(tail) || !exists(lookalike) || !exists(heldPath) || d.TrackedBytes() != quota-8*mb {
		t.Fatalf("canonical eviction with lookalike: room=%t evictions=%v tracked=%d", room, evictions, d.TrackedBytes())
	}
}

func TestCatchupQuotaWalkRejectsIncompleteAccounting(t *testing.T) {
	d := evictEnv(t)
	victim, other := strings.Repeat("a", 40), strings.Repeat("b", 40)
	path, tail := d.filePath(victim, 1), d.tailPath(other, 1)
	sparseFile(t, path, quota-mb, time.Hour)
	sparseFile(t, tail, mb, time.Hour)
	d.credit(path, quota-mb)
	d.credit(tail, mb)

	original := quotaEntryInfo
	t.Cleanup(func() { quotaEntryInfo = original })
	quotaEntryInfo = func(root *os.Root, name string) (os.FileInfo, error) {
		if strings.HasSuffix(name, tailSuffix) {
			return nil, os.ErrPermission
		}
		return original(root, name)
	}
	for _, checkOnly := range []bool{true, false} {
		d.mu.Lock()
		evicted, room := d.enforceQuotaLocked(mb, evictOpts{
			trigger: TriggerCatchup, policy: EvictNeverPlayed, checkOnly: checkOnly})
		d.mu.Unlock()
		if room || len(evicted) != 0 || !exists(path) || d.TrackedBytes() != quota || d.ledger[tail] != mb {
			t.Fatalf("checkOnly=%v room=%v evicted=%v tracked=%d ledger=%v", checkOnly, room, evicted, d.TrackedBytes(), d.ledger)
		}
	}
}
