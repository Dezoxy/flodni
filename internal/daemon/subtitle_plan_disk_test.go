package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/mkvfilter"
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
	return filepath.Join(dir, subtitlePlanDiskDir, subtitlePlanSlotName(digest))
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
		if err := os.WriteFile(other, record, 0600); err != nil {
			t.Fatal(err)
		}
		if p, hit := disk.load(t.Context(), changed); hit || p != nil {
			t.Fatalf("accepted a copied record under another key: %v", p)
		}
	}
}

func TestSubtitlePlanDiskCollisionIsAMiss(t *testing.T) {
	dir := t.TempDir()
	disk, _ := openSubtitleDiskForTest(t, dir)
	var older, newer subtitleFileKey
	keys := make(map[string]subtitleFileKey)
	for id := 1; id <= (1<<16)+1; id++ {
		key := subtitleFileKey{hash: testHash, fileID: id, size: 512}
		digest, _ := subtitlePlanKeyDigest(key)
		slot := subtitlePlanSlotName(digest)
		if previous, found := keys[slot]; found {
			older, newer = previous, key
			break
		}
		keys[slot] = key
	}
	if newer.fileID == 0 {
		t.Fatal("did not find a collision in the bounded slot space")
	}
	disk.save(older, nil)
	disk.save(newer, nil)
	if !disk.drain(t.Context()) {
		t.Fatal("writes did not drain")
	}
	if p, hit := disk.load(t.Context(), older); hit || p != nil {
		t.Fatalf("collision was a hit for an evicted key: %v", p)
	}
	if p, hit := disk.load(t.Context(), newer); !hit || p != nil {
		t.Fatalf("replacement was not a no-op hit: %v, %v", p, hit)
	}
	entries, err := os.ReadDir(filepath.Join(dir, subtitlePlanDiskDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("cache directory has %d entries, want one lock and one record", len(entries))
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
			disk.work(func(_ context.Context, _ [sha256.Size]byte, _ int64) (*mkvfilter.Projection, bool) {
				lookups++
				started <- struct{}{}
				<-release
				return nil, true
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
