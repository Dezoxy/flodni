package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

func openSubtitleDiskForTest(t *testing.T, dir string) (*subtitlePlanDisk, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	disk := newSubtitlePlanDisk(ctx, dir)
	if disk == nil {
		cancel()
		t.Fatal("could not open subtitle plan disk cache")
	}
	closeDisk := func() {
		cancel()
		disk.wait(context.Background())
	}
	t.Cleanup(closeDisk)
	return disk, closeDisk
}

func subtitleDiskEntryPath(t *testing.T, dir string, key subtitleFileKey) string {
	t.Helper()
	digest, ok := subtitlePlanKeyDigest(key)
	if !ok {
		t.Fatal("invalid fixture key")
	}
	return filepath.Join(dir, subtitlePlanDiskDir, subtitlePlanRecordPath(digest))
}

func TestSubtitlePlanDiskRestartAndNoOp(t *testing.T) {
	dir := t.TempDir()
	data, _ := subtitleViewFixture(t)
	size := int64(len(data))
	projection, err := mkvfilter.Plan(bytes.NewReader(data), size)
	if err != nil || projection == nil {
		t.Fatalf("plan = %v, %v", projection, err)
	}
	key := subtitleFileKey{hash: testHash, fileID: 1, size: size}
	empty := subtitleFileKey{hash: testHash, fileID: 2, size: size}
	disk, closeDisk := openSubtitleDiskForTest(t, dir)
	disk.save(key, projection)
	disk.save(empty, nil)
	if !disk.drain(t.Context()) {
		t.Fatal("writes did not drain before restart")
	}
	closeDisk()

	restarted, _ := openSubtitleDiskForTest(t, dir)
	cached, hit := restarted.load(t.Context(), key)
	if !hit || cached == nil {
		t.Fatalf("restart returned projection=%v hit=%v", cached, hit)
	}
	got, want := bytes.Clone(data), bytes.Clone(data)
	cached.Apply(got, 0)
	projection.Apply(want, 0)
	if !bytes.Equal(got, want) {
		t.Fatalf("restarted plan produced %x, want %x", got, want)
	}
	rawHash, err := hex.DecodeString(key.hash)
	if err != nil {
		t.Fatal(err)
	}
	legacy := key
	legacy.hash = base32.StdEncoding.EncodeToString(rawHash)
	if p, hit := restarted.load(t.Context(), legacy); !hit || p == nil {
		t.Fatalf("restart missed the same torrent under its base32 hash: %v, %v", p, hit)
	}
	if cached, hit := restarted.load(t.Context(), empty); !hit || cached != nil {
		t.Fatalf("restart returned no-op projection=%v hit=%v", cached, hit)
	}
	for _, path := range []string{subtitleDiskEntryPath(t, dir, key), subtitleDiskEntryPath(t, dir, empty)} {
		info, err := os.Stat(path)
		if err != nil || info.Size() > subtitlePlanDiskRecordLimit || info.Mode().Perm() != 0600 {
			t.Fatalf("entry at %s: %v (%v)", path, info, err)
		}
	}
}

func TestSubtitlePlanDiskRejectsBadRecords(t *testing.T) {
	dir := t.TempDir()
	disk, _ := openSubtitleDiskForTest(t, dir)
	key := subtitleFileKey{hash: testHash, fileID: 3, size: 100}
	path := subtitleDiskEntryPath(t, dir, key)
	disk.save(key, nil)
	if !disk.drain(t.Context()) {
		t.Fatal("writes did not drain")
	}
	record, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := subtitlePlanKeyDigest(key)
	incorrectVersion := bytes.Clone(record)
	incorrectVersion[len(subtitlePlanDiskMagic)-1] ^= 1
	updatedSum := sha256.Sum256(incorrectVersion[:len(incorrectVersion)-sha256.Size])
	copy(incorrectVersion[len(incorrectVersion)-sha256.Size:], updatedSum[:])
	corrupt := bytes.Clone(record)
	corrupt[len(corrupt)-1] ^= 1

	for name, invalid := range map[string][]byte{
		"corrupt checksum":                      corrupt,
		"truncated":                             record[:len(record)-1],
		"unknown version":                       incorrectVersion,
		"oversized":                             make([]byte, subtitlePlanDiskRecordLimit+1),
		"malformed payload with valid checksum": subtitlePlanRecord(digest, []byte{1, 2, 3}),
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.WriteFile(path, invalid, 0600); err != nil {
				t.Fatal(err)
			}
			if p, hit := disk.load(t.Context(), key); hit || p != nil {
				t.Fatalf("invalid record was a hit: %v", p)
			}
		})
	}
	for _, changed := range []subtitleFileKey{
		{hash: "abcdef0123456789abcdef0123456789abcdef01", fileID: key.fileID, size: key.size},
		{hash: key.hash, fileID: key.fileID + 1, size: key.size},
		{hash: key.hash, fileID: key.fileID, size: key.size + 1},
	} {
		other := subtitleDiskEntryPath(t, dir, changed)
		if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(other, record, 0600); err != nil {
			t.Fatal(err)
		}
		if p, hit := disk.load(t.Context(), changed); hit || p != nil {
			t.Fatalf("accepted a copied record under another key: %v", p)
		}
	}
}

func legacyCollision(t *testing.T) (subtitleFileKey, subtitleFileKey) {
	t.Helper()
	keys := make(map[string]subtitleFileKey)
	for id := 1; id <= (1<<16)+1; id++ {
		key := subtitleFileKey{hash: testHash, fileID: id, size: 512}
		digest, _ := subtitlePlanKeyDigest(key)
		slot := subtitlePlanSlotName(digest)
		if previous, found := keys[slot]; found {
			return previous, key
		}
		keys[slot] = key
	}
	t.Fatal("did not find a collision in the bounded slot space")
	return subtitleFileKey{}, subtitleFileKey{}
}

func TestSubtitlePlanDiskCollisionsSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	disk, closeDisk := openSubtitleDiskForTest(t, dir)
	a, b := legacyCollision(t)
	for _, key := range []subtitleFileKey{a, b} {
		if err := disk.persistVerified(t.Context(), key, nil); err != nil {
			t.Fatal(err)
		}
	}
	closeDisk()
	restarted, _ := openSubtitleDiskForTest(t, dir)
	for _, key := range []subtitleFileKey{a, b} {
		if p, hit, err := restarted.lookupStored(t.Context(), key); err != nil || !hit || p != nil {
			t.Fatalf("reopened plan = %v, hit %v, err %v", p, hit, err)
		}
	}
	if stats := restarted.storageStats(); !stats.ready || stats.sharded != 2 || stats.legacy != 0 {
		t.Fatalf("reopened inventory = %+v", stats)
	}
}

func createLegacySubtitlePlan(t *testing.T, dir string, key subtitleFileKey) string {
	t.Helper()
	root := filepath.Join(dir, subtitlePlanDiskDir)
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	digest, ok := subtitlePlanKeyDigest(key)
	if !ok {
		t.Fatal("invalid fixture key")
	}
	entry := filepath.Join(root, subtitlePlanSlotName(digest))
	if err := os.WriteFile(entry, subtitlePlanRecord(digest, nil), 0600); err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestSubtitlePlanDiskLegacyFallbackAndQuota(t *testing.T) {
	dir := t.TempDir()
	legacy, other := legacyCollision(t)
	path := createLegacySubtitlePlan(t, dir, legacy)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	unit, err := subtitlePlanBlockBytes(root)
	_ = root.Close()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	disk := openSubtitlePlanDisk(ctx, dir, 2*unit, nil)
	if disk == nil {
		cancel()
		t.Fatal("could not open cache")
	}
	t.Cleanup(func() {
		cancel()
		disk.wait(context.Background())
	})
	if p, hit, err := disk.lookupStored(t.Context(), legacy); err != nil || !hit || p != nil {
		t.Fatalf("legacy plan = %v, hit %v, err %v", p, hit, err)
	}
	if p, hit, err := disk.lookupStored(t.Context(), other); err != nil || hit || p != nil {
		t.Fatalf("legacy collision = %v, hit %v, err %v", p, hit, err)
	}
	if err := disk.persistVerified(t.Context(), legacy, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(subtitleDiskEntryPath(t, dir, legacy)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("compatible legacy plan consumed more space: %v", err)
	}
	a := newTestApp(t)
	a.subtitlePlanMount.Store(&subtitleMount{disk: disk})
	if !subtitlePassStorageReady() {
		t.Fatal("declined a grant with room for one more record")
	}
	if err := disk.persistVerified(t.Context(), other, nil); err != nil {
		t.Fatal(err)
	}
	if subtitlePassStorageReady() {
		t.Fatal("maintenance could request more pieces while the record quota was full")
	}
	fullCount := subtitleMetrics.writeFailures[subtitleWriteQuotaFull].Load()
	extra := subtitleFileKey{hash: testHash, fileID: 1 + max(legacy.fileID, other.fileID), size: 512}
	if err := disk.persistVerified(t.Context(), extra, nil); !errors.Is(err, errSubtitlePlanDiskFull) {
		t.Fatalf("save over quota returned %v", err)
	}
	if got := subtitleMetrics.writeFailures[subtitleWriteQuotaFull].Load(); got != fullCount+1 {
		t.Fatalf("quota failures = %d, want %d", got, fullCount+1)
	}
	if err := disk.persistVerified(t.Context(), other, nil); err != nil {
		t.Fatalf("an existing plan should remain usable at quota: %v", err)
	}
	if stats := disk.storageStats(); !stats.ready || stats.bytes != 2*unit || stats.legacy != 1 || stats.sharded != 1 {
		t.Fatalf("full inventory = %+v, want one record from each layout", stats)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("compatible legacy plan was removed: %v", err)
	}
	cancel()
	if !disk.wait(t.Context()) {
		t.Fatal("writer did not stop")
	}
	restarted, _ := openSubtitleDiskForTest(t, dir)
	for _, key := range []subtitleFileKey{legacy, other} {
		if p, hit, err := restarted.lookupStored(t.Context(), key); err != nil || !hit || p != nil {
			t.Fatalf("reopened plan = %v, hit %v, err %v", p, hit, err)
		}
	}
}

func TestSubtitlePlanUnverifiedMountCannotGrow(t *testing.T) {
	// A directory on the parent's filesystem cannot serve as a dedicated volume.
	dir := filepath.Join(t.TempDir(), "cache", "index")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	guard := warmup.OpenAllocationGuard(dir, 200)
	defer func() { _ = guard.Close() }()
	if disk := openSubtitlePlanDisk(t.Context(), dir, subtitlePlanDiskQuota, guard); disk != nil {
		t.Fatal("created a store on an unverified volume")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("unverified directory changed: %d entries, %v", len(entries), err)
	}
}

func TestSubtitlePlanDiskSurvivesMediaEviction(t *testing.T) {
	hash := useDiskWarmup(t)
	key := subtitleFileKey{hash: hash, fileID: 2, size: 1 << 20}
	cache := warmup.DiskWarmup
	prevOpen, prevPlayed := warmup.IsOpen, warmup.IsPlayed
	warmup.IsOpen = func(warmup.FileKey) bool { return false }
	warmup.IsPlayed = func(warmup.FileKey) bool { return false }
	t.Cleanup(func() { warmup.IsOpen, warmup.IsPlayed = prevOpen, prevPlayed })
	cache.WriteChunk(key.hash, key.fileID, make([]byte, key.size), 0)
	waitUntil(t, "media head write", func() bool {
		return cache.GetAvailableRange(key.hash, key.fileID) == key.size
	})
	disk, closeDisk := openSubtitleDiskForTest(t, warmDir)
	if err := disk.persistVerified(t.Context(), key, nil); err != nil {
		t.Fatal(err)
	}
	if n, reason := cache.EvictFile(warmup.FileKey{Hash: key.hash, FileIdx: key.fileID}, nil); reason != "" || n == 0 {
		t.Fatalf("media eviction = %d bytes, %q", n, reason)
	}
	if cache.GetAvailableRange(key.hash, key.fileID) > 0 {
		t.Fatal("media eviction left the head")
	}
	closeDisk()
	reopened, _ := openSubtitleDiskForTest(t, warmDir)
	if p, hit, err := reopened.lookupStored(t.Context(), key); err != nil || !hit || p != nil {
		t.Fatalf("media eviction changed the plan: %v, hit %v, err %v", p, hit, err)
	}
}

func TestSubtitlePlanDiskRejectsUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	key := subtitleFileKey{hash: testHash, fileID: 3, size: 100}
	missing := filepath.Join(dir, "missing")
	fsRoot := string(os.PathSeparator)
	rootAlias := filepath.Join(dir, "root-alias")
	if err := os.Symlink(fsRoot, rootAlias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", missing, fsRoot, rootAlias, "/proc"} {
		bypass := newSubtitlePlanDisk(t.Context(), path)
		if bypass != nil {
			t.Fatalf("opened unavailable directory %q", path)
		}
		bypass.save(key, nil)
		if p, hit := bypass.load(t.Context(), key); hit || p != nil || !bypass.drain(t.Context()) {
			t.Fatal("disabled cache must be a nil-safe miss")
		}
		bypass.wait(context.Background())
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatalf("cache created a missing warmup directory: %v", err)
	}

	outside := t.TempDir()
	cacheDir := filepath.Join(dir, subtitlePlanDiskDir)
	if err := os.Symlink(outside, cacheDir); err != nil {
		t.Fatal(err)
	}
	if disk := newSubtitlePlanDisk(t.Context(), dir); disk != nil {
		t.Fatal("opened a symlinked cache root")
	}
	if err := os.Remove(cacheDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cacheDir, 0755); err != nil {
		t.Fatal(err)
	}
	if disk := newSubtitlePlanDisk(t.Context(), dir); disk != nil {
		t.Fatal("opened a cache root accessible to other users")
	}
	if err := os.Chmod(cacheDir, 0700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(cacheDir, subtitlePlanDiskLock)
	if err := syscall.Mkfifo(lockPath, 0600); err != nil {
		t.Fatal(err)
	}
	if disk := newSubtitlePlanDisk(t.Context(), dir); disk != nil {
		t.Fatal("opened a cache with a FIFO writer lock")
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(cacheDir, subtitlePlanDiskStage)
	outsideFile := filepath.Join(outside, "unrelated")
	digest, _ := subtitlePlanKeyDigest(key)
	outsideRecord := subtitlePlanRecord(digest, nil)
	if err := os.WriteFile(outsideFile, outsideRecord, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, stage); err != nil {
		t.Fatal(err)
	}
	disk, _ := openSubtitleDiskForTest(t, dir)
	if second := newSubtitlePlanDisk(t.Context(), dir); second != nil {
		t.Fatal("opened a second writer in the same cache directory")
	}
	if _, err := os.Lstat(stage); !os.IsNotExist(err) {
		t.Fatalf("abandoned stage still exists: %v", err)
	}
	entry := subtitleDiskEntryPath(t, dir, key)
	if err := os.MkdirAll(filepath.Dir(entry), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, entry); err != nil {
		t.Fatal(err)
	}
	if p, hit := disk.load(t.Context(), key); hit || p != nil {
		t.Fatal("followed a symlinked record")
	}
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(entry, 0600); err != nil {
		t.Fatal(err)
	}
	if p, hit := disk.load(t.Context(), key); hit || p != nil {
		t.Fatal("loaded a FIFO record")
	}
	disk.save(key, nil)
	if !disk.drain(t.Context()) {
		t.Fatal("writes did not drain")
	}
	if info, err := os.Stat(entry); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("cache did not safely replace the bad entry: %v, %v", info, err)
	}
	if data, err := os.ReadFile(outsideFile); err != nil || !bytes.Equal(data, outsideRecord) {
		t.Fatalf("changed file outside cache: %q, %v", data, err)
	}
}

func TestSubtitlePlanDiskUnsafeShardFailsInventoryButKeepsLegacy(t *testing.T) {
	dir := t.TempDir()
	legacy, other := legacyCollision(t)
	createLegacySubtitlePlan(t, dir, legacy)
	entry := subtitleDiskEntryPath(t, dir, other)
	shard := filepath.Dir(entry)
	if err := os.Mkdir(filepath.Dir(shard), 0700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, shard); err != nil {
		t.Fatal(err)
	}
	otherDigest, _ := subtitlePlanKeyDigest(other)
	outsideRecord := filepath.Join(outside, filepath.Base(entry))
	if err := os.WriteFile(outsideRecord, subtitlePlanRecord(otherDigest, nil), 0600); err != nil {
		t.Fatal(err)
	}
	disk, _ := openSubtitleDiskForTest(t, dir)
	if p, hit, err := disk.lookupStored(t.Context(), legacy); err != nil || !hit || p != nil {
		t.Fatalf("legacy plan = %v, hit %v, err %v", p, hit, err)
	}
	if p, hit, err := disk.lookupStored(t.Context(), other); !errors.Is(err, errSubtitlePlanDiskUnsafePath) || hit || p != nil {
		t.Fatalf("unsafe shard = %v, hit %v, err %v", p, hit, err)
	}
	if stats := disk.storageStats(); stats.ready {
		t.Fatalf("inventory ignored the unsafe shard: %+v", stats)
	}
	distinct := subtitleFileKey{hash: testHash, fileID: 1 + max(legacy.fileID, other.fileID), size: 133}
	if err := disk.persistVerified(t.Context(), distinct, nil); !errors.Is(err, errSubtitlePlanDiskUnavailable) {
		t.Fatalf("write with incomplete inventory returned %v", err)
	}
}

func TestSubtitlePlanDiskRecordsWriteError(t *testing.T) {
	dir := t.TempDir()
	disk, _ := openSubtitleDiskForTest(t, dir)
	stage := filepath.Join(dir, subtitlePlanDiskDir, subtitlePlanDiskStage)
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	before := subtitleMetrics.writeFailures[subtitleWriteIO].Load()
	disk.save(subtitleFileKey{hash: testHash, fileID: 1, size: 128}, nil)
	if !disk.drain(t.Context()) {
		t.Fatal("write did not drain")
	}
	if got := subtitleMetrics.writeFailures[subtitleWriteIO].Load() - before; got != 1 {
		t.Fatalf("observed %d write errors, want one", got)
	}
}

func TestSubtitlePlanDiskConcurrentAccessAndShutdown(t *testing.T) {
	disk, closeDisk := openSubtitleDiskForTest(t, t.TempDir())
	key := subtitleFileKey{hash: testHash, fileID: 1, size: 128}
	disk.save(key, nil)
	if !disk.drain(t.Context()) {
		t.Fatal("writes did not drain")
	}
	const clients = 8
	var wg sync.WaitGroup
	ready := make(chan struct{}, clients)
	startTraffic := make(chan struct{})
	accessed := make(chan struct{}, clients)
	startShutdown := make(chan struct{})
	for range clients {
		wg.Go(func() {
			if p, hit := disk.load(t.Context(), key); p != nil || !hit {
				t.Errorf("started with a cache miss: %v, %v", p, hit)
			}
			ready <- struct{}{}
			<-startTraffic
			for i := range 32 {
				disk.save(key, nil)
				if p, _ := disk.load(t.Context(), key); p != nil {
					t.Errorf("no-op cache returned an edit: %v", p)
				}
				if i == 0 {
					accessed <- struct{}{}
					<-startShutdown
				}
			}
		})
	}
	// Complete the required initial hits before writes can saturate the queue.
	for range clients {
		<-ready
	}
	close(startTraffic)
	for range clients {
		<-accessed
	}
	// Each client did a save and lookup and has more work as shutdown begins.
	close(startShutdown)
	closeDisk()
	wg.Wait()
	if p, hit := disk.load(t.Context(), key); hit || p != nil || disk.drain(t.Context()) {
		t.Fatalf("closed cache is active: %v, %v", p, hit)
	}
	disk.save(key, nil)
}

func TestSubtitlePlanDiskTimeoutsWithAStalledWorker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mountCtx, cancelMount := context.WithCancel(t.Context())
		disk := &subtitlePlanDisk{
			ctx: mountCtx, jobs: make(chan subtitlePlanDiskJob, subtitlePlanDiskQueueLimit), done: make(chan struct{}),
		}
		mount := &subtitleMount{ctx: mountCtx, cancel: cancelMount, disk: disk}
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		lookups := 0
		go func() {
			defer close(disk.done)
			disk.work(func(_ context.Context, _ [sha256.Size]byte, _ int64) subtitlePlanDiskResult {
				lookups++
				started <- struct{}{}
				<-release
				return subtitlePlanDiskResult{hit: true}
			})
		}()
		defer func() {
			cancelMount()
			close(release)
			disk.wait(context.Background())
		}()

		key := subtitleFileKey{hash: testHash, fileID: 1, size: 128}
		startLookup := func(ctx context.Context) <-chan bool {
			hit := make(chan bool, 1)
			go func() {
				_, found := disk.load(ctx, key)
				hit <- found
			}()
			<-started
			return hit
		}

		ctx, cancel := context.WithCancel(t.Context())
		hit := startLookup(ctx)
		cancel()
		if <-hit {
			t.Fatal("canceled lookup reported a cache hit")
		}
		start := time.Now()
		if p, hit := disk.load(t.Context(), key); hit || p != nil {
			t.Fatal("lookup behind a stalled worker reported a cache hit")
		}
		if elapsed := time.Since(start); elapsed != subtitlePlanDiskLookupLimit {
			t.Fatalf("lookup waited %v behind stalled worker, want %v", elapsed, subtitlePlanDiskLookupLimit)
		}

		// The expired lookup occupies one slot until the worker returns.
		queuedCtx, cancelQueued := context.WithCancel(t.Context())
		defer cancelQueued()
		queued := make(chan bool, subtitlePlanDiskQueueLimit-1)
		for range cap(queued) {
			go func() {
				_, found := disk.load(queuedCtx, key)
				queued <- found
			}()
		}
		synctest.Wait()
		if len(disk.jobs) != cap(disk.jobs) {
			t.Fatal("lookups did not fill the bounded queue")
		}
		start = time.Now()
		if p, hit := disk.load(t.Context(), key); hit || p != nil || time.Since(start) != 0 {
			t.Fatal("lookup waited for a saturated queue")
		}
		maintenanceCtx, cancelMaintenance := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancelMaintenance()
		if p, hit, err := disk.lookupStored(maintenanceCtx, key); !errors.Is(err, context.DeadlineExceeded) || hit || p != nil {
			t.Fatalf("maintenance lookup got %v, hit %v, err %v", p, hit, err)
		}
		cancelQueued()
		for range cap(queued) {
			if <-queued {
				t.Fatal("canceled queued lookup reported a cache hit")
			}
		}

		release <- struct{}{}
		drainCtx, cancelDrain := context.WithTimeout(t.Context(), time.Second)
		defer cancelDrain()
		if !disk.drain(drainCtx) {
			t.Fatal("worker was still running an expired queued lookup")
		}
		if lookups != 1 {
			t.Fatalf("worker ran an expired queued lookup: %d reads", lookups)
		}

		hit = startLookup(t.Context())
		start = time.Now()
		stopSubtitleMount(mount)
		if elapsed := time.Since(start); elapsed != subtitlePlanDiskStopLimit {
			t.Fatalf("shutdown waited %v for stalled worker, want %v", elapsed, subtitlePlanDiskStopLimit)
		}
		if <-hit {
			t.Fatal("lookup survived mount cancellation")
		}
		select {
		case <-disk.done:
			t.Fatal("worker exited without its stalled operation returning")
		default:
		}
		release <- struct{}{}
		if !disk.wait(t.Context()) {
			t.Fatal("worker did not exit after the stalled operation returned")
		}
	})
}

func TestSubtitlePlanDiskVersionOneOnlyReusesLegacyMatroskaEdits(t *testing.T) {
	data, _ := subtitleViewFixture(t)
	size := int64(len(data))
	projection, err := mkvfilter.Plan(bytes.NewReader(data), size)
	if err != nil || projection == nil {
		t.Fatal("could not plan Matroska fixture")
	}
	mkv, ok := mkvfilter.EncodeCachedProjection(projection, size)
	if !ok {
		t.Fatal("could not encode Matroska fixture")
	}

	mp4 := []byte{0, 0, 0, 0, 0, 0, 0, 12, 0, 0, 0, 4, 4}
	for _, sharded := range []bool{false, true} {
		name := "flat"
		if sharded {
			name = "sharded"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			disk, _ := openSubtitleDiskForTest(t, dir)
			key := subtitleFileKey{hash: testHash, fileID: 1, size: size}
			digest, _ := subtitlePlanKeyDigest(key)
			path := filepath.Join(dir, subtitlePlanDiskDir, subtitlePlanSlotName(digest))
			if sharded {
				path = subtitleDiskEntryPath(t, dir, key)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
			}
			for label, tc := range map[string]struct {
				payload []byte
				hit     bool
			}{
				"empty old record":  {nil, false},
				"Matroska old edit": {mkv, true},
				"MP4 kind under v1": {mp4, false},
			} {
				t.Run(label, func(t *testing.T) {
					record := subtitlePlanRecord(digest, tc.payload)
					record[len(subtitlePlanDiskMagic)-1] = 1
					checksum := sha256.Sum256(record[:len(record)-sha256.Size])
					copy(record[len(record)-sha256.Size:], checksum[:])
					if err := os.WriteFile(path, record, 0600); err != nil {
						t.Fatal(err)
					}
					cached, hit := disk.load(t.Context(), key)
					if hit != tc.hit || (cached != nil) != tc.hit {
						t.Fatalf("v1 hit=%v want %v", hit, tc.hit)
					}
				})
			}
		})
	}
}
