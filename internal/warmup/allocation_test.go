package warmup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func testAllocationGuard(t *testing.T, dir string, room int64) *AllocationGuard {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	file, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		t.Fatal(err)
	}
	g := &AllocationGuard{
		root: root, dir: file, limit: 200 << 30,
		sample: func() (allocationStats, error) {
			return allocationStats{
				used:      (200 << 30) - allocationCheckpoint - allocationSlack - allocationPlanSpace - room,
				available: 2 << 30,
				block:     4096,
			}, nil
		},
	}
	t.Cleanup(func() { _ = g.Close() })
	return g
}

func TestAllocationGuardConcurrentPeaksAndPlanReserve(t *testing.T) {
	g := testAllocationGuard(t, t.TempDir(), 24<<10)
	var wg sync.WaitGroup
	results := make(chan func(bool), 8)
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if finish, ok := g.reserve(4<<10, true); ok {
				results <- finish
			}
		}()
	}
	wg.Wait()
	close(results)
	if len(results) != 2 || !g.Snapshot().Available {
		t.Fatalf("got %d reservations, want 2 with mounted cache still available", len(results))
	}
	finishPlan, ok := g.ReservePlan(20 << 10)
	if !ok {
		t.Fatal("media reservations denied the separate plan allowance")
	}
	finishPlan(true)
	for release := range results {
		release(true)
		release(true)
	}
	if got := g.Snapshot(); got.Refusals != 6 || got.ReservedBytes != allocationCheckpoint+allocationSlack {
		t.Fatalf("unexpected accounting: %+v", got)
	}
}

func TestAllocationGuardReconcilesOnlyPriorEpoch(t *testing.T) {
	g := testAllocationGuard(t, t.TempDir(), 64<<10)
	start, proceed := make(chan struct{}), make(chan struct{})
	g.syncDisk = func() error { close(start); <-proceed; return nil }
	release, ok := g.reserve(4<<10, true)
	if !ok {
		t.Fatal("first write denied")
	}
	release(false)
	g.mu.Lock()
	g.kickSync()
	done := g.syncDone
	g.mu.Unlock()
	<-start

	second, ok := g.reserve(4<<10, true)
	if !ok {
		close(proceed)
		t.Fatal("growth safely below cap denied while flushing")
	}
	second(false)
	close(proceed)
	<-done
	if got := g.Snapshot().ReservedBytes; got != allocationCheckpoint+allocationSlack+(12<<10) {
		t.Fatalf("flush did not retain the new epoch: %d", got)
	}
	g.syncDisk = func() error { return errors.New("test disk failure") }
	g.mu.Lock()
	g.kickSync()
	done = g.syncDone
	g.mu.Unlock()
	<-done
	if got := g.Snapshot().ReservedBytes; got != allocationCheckpoint+allocationSlack+(12<<10) {
		t.Fatalf("failed flush released pending allocation: %d", got)
	}
}

func TestAllocationGuardCapDeclinesEachWriteAndServesWarmHit(t *testing.T) {
	d := evictEnv(t)
	d.allocation = testAllocationGuard(t, d.dir, 0)
	d.indexDir = d.dir
	data := []byte("verified warm head")
	old := d.filePath("existing", 1)
	if err := os.WriteFile(old, data, 0600); err != nil {
		t.Fatal(err)
	}
	head := d.filePath("new", 1)
	d.writeHeadLocked(head, 0, data)
	d.writeTail("new", 1, data, 12<<20-int64(len(data)), 12<<20)
	tail := d.tailPath("new", 1)
	marker := filepath.Join(d.dir, "test.marker")
	d.writeDenseMarker(marker)
	for _, absent := range []string{head, tail, marker} {
		if _, err := os.Stat(absent); !os.IsNotExist(err) {
			t.Fatalf("new entry appeared at cap: %v", err)
		}
	}

	f, err := os.OpenFile(old, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	ch := &cachedHandle{f: f}
	if _, _, err := d.writeWindow(old, ch, data, int64(len(data)), nil); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("head or tail append accepted: %v", err)
	}
	if _, _, err := d.stageFillWrite(old, ch, data, int64(len(data)), []tailSpan{{0, int64(len(data))}}, false); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("staged replacement accepted: %v", err)
	}
	tr := d.tailRangeFor(old)
	tr.add(0, int64(len(data)))
	if !d.saveCoverage(f, old, 0, int64(len(data)), tr, false) {
		t.Fatal("readable old data failed sync")
	}
	if _, err := os.Stat(old + coverSuffix); !os.IsNotExist(err) {
		t.Fatalf("coverage created at cap: %v", err)
	}
	got := make([]byte, len(data))
	if n, err := d.ReadAt("existing", 1, got, 0); n != len(data) || err != nil || !bytes.Equal(got, data) {
		t.Fatalf("cap affected a warm read: n=%d err=%v got=%q", n, err, got)
	}
}

func TestAllocationGuardPlaybackRefusalKeepsReadableVictimAtMediaQuota(t *testing.T) {
	d := evictEnv(t)
	d.allocation = testAllocationGuard(t, d.dir, -(1 << 30))
	FileSize = 64 * mb
	old := d.filePath("oldest", 1)
	// Account sparse files by apparent size in this test to model a full index
	// without physically allocating a GiB. Keep every head within its bound.
	for i := 0; i < 17; i++ {
		path := d.filePath(fmt.Sprintf("other-%02d", i), 1)
		if i == 0 {
			path = old
		}
		sparseFile(t, path, 63*mb, time.Duration(17-i)*time.Hour)
	}
	setTotal(d, 17*63*mb)
	d.processWrite("new", 1, bytes.Repeat([]byte{7}, 4096), 0)
	if !exists(old) || exists(d.filePath("new", 1)) {
		t.Fatal("an aggregate refusal deleted a resident victim or created a head")
	}
	if n, err := d.ReadAt("oldest", 1, make([]byte, 4096), 0); n != 4096 || err != nil {
		t.Fatalf("previous head not readable: n=%d err=%v", n, err)
	}
}

func TestAllocationGuardRollingReservesBeforeChoosingVictims(t *testing.T) {
	for _, test := range []struct {
		name       string
		room       int64
		wantWarmed bool
	}{
		{name: "over aggregate cap", room: -(1 << 30)},
		{name: "only scratch would fit", room: 18 << 20},
		{name: "held peak permits normal rollover", room: fillAllocationPeak(9<<20, 5<<20, true, true) + 32<<10, wantWarmed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newSwarm(fillFile).allArrive()
			d := fillEnv(t, s)
			oldA, oldB, oldC := strings.Repeat("a", 40)+"-1", strings.Repeat("b", 40)+"-1", strings.Repeat("c", 40)+"-1"
			crowded(t, d, map[string]time.Duration{oldA: 3 * time.Hour, oldB: 2 * time.Hour, oldC: time.Hour})
			d.indexDir = d.dir
			d.allocation = testAllocationGuard(t, d.dir, test.room)
			planDir := filepath.Join(d.dir, "subtitle-plans")
			if err := os.Mkdir(planDir, 0700); err != nil {
				t.Fatal(err)
			}
			plan := filepath.Join(planDir, "retained-plan")
			if err := os.WriteFile(plan, []byte("plan"), 0600); err != nil {
				t.Fatal(err)
			}
			req := fillReq()
			req.Trigger = TriggerCatchup
			res, err := d.FillWindows(req)
			if test.wantWarmed {
				if err != nil || res.HeadBytes == 0 || res.Evicted == 0 || s.fetchCount() == 0 ||
					exists(filepath.Join(d.dir, oldA+warmupSuffix)) {
					t.Fatalf("healthy rolling fill expected: %+v, fetches=%d, err=%v", res, s.fetchCount(), err)
				}
			} else {
				if !errors.Is(err, ErrNoRoom) || s.fetchCount() != 0 || s.requestCount() != 0 || res.Evicted != 0 {
					t.Fatalf("unsafe rolling fill was not declined early: %+v, err=%v", res, err)
				}
				for _, old := range []string{oldA, oldB, oldC} {
					if !exists(filepath.Join(d.dir, old+warmupSuffix)) || !exists(filepath.Join(d.dir, old+tailSuffix)) {
						t.Fatalf("old cache unit %s was lost before admission", old)
					}
				}
				if exists(d.filePath(req.Key.Hash, req.Key.FileIdx)) {
					t.Fatal("refused fill left a target head")
				}
			}
			if !exists(plan) {
				t.Fatal("rolling media handling removed an independent subtitle plan")
			}
		})
	}
}

func TestAllocationGuardStorageFullPreflightsWithoutFetch(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	d.allocation = testAllocationGuard(t, d.dir, 0)
	req := fillReq()
	req.RoomOnly = true
	if _, err := d.FillWindows(req); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("read-only room check returned %v at aggregate cap", err)
	}
	d.fillIndexTail(tailJob{
		path: d.tailPath(req.Key.Hash, req.Key.FileIdx), hash: req.Key.Hash, fileID: req.Key.FileIdx,
		fileSize: req.FileSize, context: t.Context(),
	})
	if s.fetchCount() != 0 || s.requestCount() != 0 {
		t.Fatalf("preflights requested data at aggregate cap: fetches %d requests %d", s.fetchCount(), s.requestCount())
	}
}

func TestAllocationGuardValidatesExt4MountAndDetectsIndexReplacement(t *testing.T) {
	if g := OpenAllocationGuard(t.TempDir(), 0); g != nil ||
		!g.CanPrepare() || g.Snapshot().Enabled || !g.MatchesIndex(nil) {
		t.Fatal("disabled allocation guard changed legacy behavior")
	}
	bad := OpenAllocationGuard(t.TempDir(), 200)
	if bad.Snapshot().Available || bad.CanPrepare() {
		t.Fatal("ordinary directory passed the dedicated mount check")
	}
	mount := os.Getenv("TEST_EXT4_MOUNT")
	if mount == "" {
		t.Skip("set TEST_EXT4_MOUNT to a disposable Docker ext4 volume")
	}
	dir, err := os.MkdirTemp(mount, ".flodni-index-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	g := OpenAllocationGuard(dir, 200)
	defer func() { _ = g.Close() }()
	if !g.Snapshot().Available {
		t.Fatal("dedicated ext4 mount not recognized")
	}
	fi, err := os.Stat(dir)
	if err != nil || !g.MatchesIndex(fi) {
		t.Fatal("index descriptor not accepted")
	}
	original := dir + ".previous"
	if err := os.Rename(dir, original); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(original)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fi, err = os.Stat(dir)
	if err != nil || g.MatchesIndex(fi) || g.Snapshot().Available || g.CanPrepare() {
		t.Fatal("replaced index acquired the old mount's permissions")
	}
}

func TestAllocationGuardRequiresExactMountFilesystemType(t *testing.T) {
	const entries = "42 10 0:11 / /cache rw - ext3 source rw\n" +
		"43 10 0:12 / /other rw - ext4 source rw\n"
	if got := findExt4Mount(strings.NewReader(entries), 42); got != 0 {
		t.Fatalf("ext3 shared magic accepted, ID %d", got)
	}
	if got := findExt4Mount(strings.NewReader(entries), 43); got != 43 {
		t.Fatalf("ext4 mount not recognized, ID %d", got)
	}
	if got := findExt4Mount(strings.NewReader(""), 43); got != 0 {
		t.Fatalf("missing mount information accepted, ID %d", got)
	}
}

func testUsenetAllocationGuard(t *testing.T, dir string, room int64) *AllocationGuard {
	t.Helper()
	g := testAllocationGuard(t, dir, room)
	fd := int(g.dir.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	g.indexDev, g.indexInode, g.indexMount = st.Dev, st.Ino, allocationMountID(fd)
	if g.indexMount == 0 {
		t.Fatal("test filesystem did not provide a mount ID")
	}
	g.usenetSample = func(int) (allocationStats, error) { return g.sample() }
	return g
}

func awaitUsenetTest[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(time.Second):
		t.Fatal("allocation guard operation stalled")
		var zero T
		return zero
	}
}

func TestAllocationGuardUsenetRequiresVerifiedMediaAllowance(t *testing.T) {
	var absent *AllocationGuard
	for _, guard := range []*AllocationGuard{absent, {}} {
		if _, ok := guard.ReserveUsenetMedia(0); ok {
			t.Fatal("unverified guard granted a Usenet reservation")
		}
		if guard.MatchesUsenetIndex(nil) {
			t.Fatal("unverified or nil guard matched a Usenet index")
		}
	}
	dir := t.TempDir()
	g := testUsenetAllocationGuard(t, dir, 12<<10)
	same, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = same.Close() }()
	other, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if !g.MatchesUsenetIndex(same) || g.MatchesUsenetIndex(other) {
		t.Fatal("Usenet guard did not check the pinned index identity")
	}
	release, ok := g.ReserveUsenetMedia(4 << 10)
	if !ok {
		t.Fatal("valid media reservation failed")
	}
	if _, ok := g.ReserveUsenetMedia(0); ok {
		t.Fatal("Usenet used reserved plan allowance")
	}
	if finishPlan, ok := g.ReservePlan(0); !ok {
		t.Fatal("separate plan reserve lost")
	} else {
		finishPlan(true)
	}
	release(true)
}

func TestAllocationSnapshotUsenetQuota(t *testing.T) {
	if got := DiskQuotaBytes(0); got != warmupQuota {
		t.Fatalf("disk quota fallback = %d", got)
	}
	if got := DiskQuotaBytes(12); got != 12<<30 {
		t.Fatalf("configured disk quota = %d", got)
	}
	reserved := int64(allocationCheckpoint + allocationSlack + allocationPlanSpace)
	if got := (AllocationSnapshot{LimitBytes: reserved - 1}).MediaLimitBytes(); got != 0 {
		t.Fatalf("media ceiling below reserves = %d", got)
	}
	if got := (AllocationSnapshot{LimitBytes: reserved + 12345}).MediaLimitBytes(); got != 12345 {
		t.Fatalf("media ceiling = %d", got)
	}
}

func TestAllocationGuardUsenetSamplesRespectConcurrentWriters(t *testing.T) {
	for _, transition := range []string{"commit", "reconcile", "new active"} {
		t.Run(transition, func(t *testing.T) {
			const bytes = 4 << 10
			const held = bytes + allocationMetadata
			g := testUsenetAllocationGuard(t, t.TempDir(), held)
			initial := g.sample
			var recentlySettled atomic.Int64
			g.sample = func() (allocationStats, error) {
				st, err := initial()
				st.used += recentlySettled.Load()
				return st, err
			}
			g.syncDisk = func() error { recentlySettled.Add(held); return nil }
			var finish func(bool)
			if transition != "new active" {
				var ok bool
				finish, ok = g.reserveMedia(bytes, false)
				if !ok {
					t.Fatal("regular media reservation rejected")
				}
				if transition == "reconcile" {
					finish(false)
				}
			}

			start, resume := make(chan struct{}), make(chan struct{})
			var release sync.Once
			defer release.Do(func() { close(resume) })
			g.usenetSample = func(int) (allocationStats, error) {
				st, err := g.sample()
				close(start)
				<-resume
				return st, err
			}
			usenet := make(chan bool, 1)
			go func() {
				release, ok := g.ReserveUsenetMedia(bytes)
				if ok {
					release(true)
				}
				usenet <- ok
			}()
			awaitUsenetTest(t, start)

			mandatory := make(chan bool, 1)
			go func() {
				switch transition {
				case "commit":
					recentlySettled.Add(held)
					finish(true)
				case "reconcile":
					g.mu.Lock()
					g.kickSync()
					reconciled := g.syncDone
					g.mu.Unlock()
					<-reconciled
				case "new active":
					release, ok := g.reserveMedia(bytes, false)
					if !ok {
						mandatory <- false
						return
					}
					finish = release
				}
				mandatory <- g.CanPrepare()
			}()
			if !awaitUsenetTest(t, mandatory) {
				t.Fatal("ordinary plan allowance changed while optional sample stalled")
			}
			release.Do(func() { close(resume) })
			if awaitUsenetTest(t, usenet) {
				t.Fatal("optional writer exceeded the media allowance")
			}
			if transition == "new active" {
				finish(true)
			}
		})
	}
}

func TestAllocationGuardUsenetCloseDoesNotWaitForSample(t *testing.T) {
	dir := t.TempDir()
	g := testUsenetAllocationGuard(t, dir, 32<<10)
	original := int(g.dir.Fd())
	start := make(chan int, 1)
	resume := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(resume) })
	checked := make(chan bool, 1)
	g.usenetSample = func(fd int) (allocationStats, error) {
		start <- fd
		<-resume
		var st unix.Stat_t
		checked <- unix.Fstat(fd, &st) == nil && st.Ino == g.indexInode && st.Dev == g.indexDev
		return g.sample()
	}
	done := make(chan bool, 1)
	go func() {
		finish, ok := g.ReserveUsenetMedia(0)
		if ok {
			finish(true)
		}
		done <- ok
	}()
	if dup := awaitUsenetTest(t, start); dup == original {
		t.Fatal("optional sample used the original descriptor")
	}
	closed := make(chan error, 1)
	go func() { closed <- g.Close() }()
	if err := awaitUsenetTest(t, closed); err != nil {
		t.Fatal(err)
	}
	if _, err := g.dir.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("original descriptor survived guard close: %v", err)
	}
	unrelated, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unrelated.Close() }()
	release.Do(func() { close(resume) })
	if !awaitUsenetTest(t, checked) {
		t.Fatal("in-progress sample lost its original mount identity")
	}
	if awaitUsenetTest(t, done) {
		t.Fatal("sample admitted a new write after guard close")
	}
}

func TestAllocationCountersNeverSample(t *testing.T) {
	var disabled *AllocationGuard
	if disabled.Counters().Enabled {
		t.Fatal("nil guard reported as enabled")
	}
	g := &AllocationGuard{limit: 100 << 30, active: 13, pending: 7, refusals: 9}
	if got := g.Counters(); !got.Enabled || got.StartupVerified {
		t.Fatalf("unverified guard: %+v", got)
	}
	g.sample = func() (allocationStats, error) {
		t.Fatal("counter snapshot sampled the filesystem")
		return allocationStats{}, nil
	}
	got := g.Counters()
	if !got.Enabled || !got.StartupVerified || got.LimitBytes != g.limit ||
		got.ReservedBytes != 20+allocationCheckpoint+allocationSlack || got.Refusals != 9 {
		t.Fatalf("guard counters: %+v", got)
	}
}

func TestAllocationTryCountersSkipsBusySample(t *testing.T) {
	sampling, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	g := &AllocationGuard{limit: 100 << 30, refusals: 3}
	g.sample = func() (allocationStats, error) {
		close(sampling)
		<-resume
		return allocationStats{}, nil
	}
	done := make(chan AllocationSnapshot, 1)
	go func() { done <- g.Snapshot() }()
	awaitUsenetTest(t, sampling)
	result := make(chan bool, 1)
	go func() {
		_, ok := g.TryCounters()
		result <- ok
	}()
	if awaitUsenetTest(t, result) {
		t.Fatal("returned allocation counters during a filesystem sample")
	}
	unblock()
	awaitUsenetTest(t, done)
	if got, ok := g.TryCounters(); !ok || got != g.Counters() {
		t.Fatalf("idle counters = %+v, ok = %v", got, ok)
	}
}
