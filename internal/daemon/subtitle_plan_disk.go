package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/library"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"

	"golang.org/x/sys/unix"
)

const (
	subtitlePlanDiskDir         = "subtitle-plans"
	subtitlePlanDiskLock        = ".writer.lock"
	subtitlePlanDiskStage       = ".pending"
	subtitlePlanDiskRecordLimit = 4 << 10
	subtitlePlanDiskQueueLimit  = 8
	subtitlePlanDiskLookupLimit = 100 * time.Millisecond
	subtitlePlanDiskStopLimit   = 100 * time.Millisecond

	// Bump the version byte whenever the planner or cached edit semantics
	// change incompatibly, including changes to when a no-op is valid.
	subtitlePlanDiskMagic       = "FLODNI\x02"
	subtitlePlanDiskLegacyMagic = "FLODNI\x01"
	subtitlePlanDiskHeaderSize  = len(subtitlePlanDiskMagic) + sha256.Size
)

var (
	errSubtitlePlanDiskUnavailable = errors.New("subtitle plan storage unavailable")
	errSubtitlePlanDiskQueueFull   = errors.New("subtitle plan storage queue full")
	errSubtitlePlanDiskUnsafePath  = errors.New("unsafe subtitle plan storage path")
	errSubtitlePlanDiskFull        = errors.New("subtitle plan storage quota full")
	errSubtitlePlanDiskUnsupported = errors.New("subtitle plan cannot be stored")
	errSubtitlePlanDiskReadback    = errors.New("saved subtitle plan failed readback")
	errSubtitlePlanDiskAdmission   = errors.New("subtitle plan storage admission refused")
)

type subtitlePlanDisk struct {
	ctx   context.Context
	root  *os.Root
	jobs  chan subtitlePlanDiskJob
	done  chan struct{}
	quota int64
	guard *warmup.AllocationGuard
	stats atomic.Pointer[subtitlePlanDiskStats]

	inventory *subtitlePlanInventory // disk worker only
}

type subtitlePlanDiskJob struct {
	digest        [sha256.Size]byte
	size          int64
	projection    *mkvfilter.Projection
	barrier       chan struct{}
	ctx           context.Context
	beforePublish func(context.Context) error
	read          bool
	reply         chan subtitlePlanDiskResult
}

type subtitlePlanDiskResult struct {
	projection *mkvfilter.Projection
	hit        bool
	err        error
}

func newSubtitlePlanDisk(ctx context.Context, warmupDir string) *subtitlePlanDisk {
	return openSubtitlePlanDisk(ctx, warmupDir, subtitlePlanDiskQuota, nil)
}

func openSubtitlePlanDisk(ctx context.Context, warmupDir string, quota int64, guard *warmup.AllocationGuard) *subtitlePlanDisk {
	if ctx == nil || ctx.Err() != nil || warmupDir == "" || filepath.Clean(warmupDir) == string(os.PathSeparator) {
		return nil
	}
	warmup, err := os.OpenRoot(warmupDir)
	if err != nil {
		return nil
	}
	defer func() { _ = warmup.Close() }()
	info, err := warmup.Stat(".")
	fsRoot, rootErr := os.Stat(string(os.PathSeparator))
	if err != nil || rootErr != nil || os.SameFile(info, fsRoot) || !guard.MatchesIndex(info) {
		return nil
	}
	// Reserve the store directory and writer lock together. On a verified
	// volume at capacity we can still open existing plans without growing it.
	finish, create := guard.ReservePlan(8 << 10)
	if create {
		defer finish(true)
	} else if !guard.Snapshot().Available {
		return nil
	}
	root, err := openSubtitlePlanDir(warmup, subtitlePlanDiskDir, create)
	if err != nil {
		return nil
	}
	lock := lockSubtitlePlanWriter(root, create)
	if lock == nil {
		_ = root.Close()
		return nil
	}
	// The previous daemon could have stopped before publishing its one stage.
	// Removing the fixed name is safe with the exclusive writer lock held.
	if err := root.Remove(subtitlePlanDiskStage); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = lock.Close()
		_ = root.Close()
		return nil
	}
	disk := &subtitlePlanDisk{
		guard: guard,
		ctx:   ctx, root: root, jobs: make(chan subtitlePlanDiskJob, subtitlePlanDiskQueueLimit), done: make(chan struct{}), quota: quota,
	}
	go func() {
		defer close(disk.done)
		defer func() { _ = disk.root.Close() }()
		defer func() { _ = lock.Close() }()
		// The initial walk covers both cache layouts once. It never blocks
		// mounting the filesystem or the foreground lookup deadline.
		if err := disk.scanInventory(); err != nil && disk.ctx.Err() == nil {
			logger.Warn("[Subtitles] Plan storage inventory failed", "err", err)
		}
		disk.work(disk.read)
	}()
	return disk
}

// Parent and child stay private. Check the directory opened by os.Root against
// Lstat's identity before operating on it, just as for the cache root.
func openSubtitlePlanDir(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !privateSubtitlePlanPath(info) {
		return nil, errSubtitlePlanDiskUnsafePath
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) || !privateSubtitlePlanPath(opened) {
		_ = root.Close()
		return nil, errSubtitlePlanDiskUnsafePath
	}
	return root, nil
}

func privateSubtitlePlanPath(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0077 == 0
}

func privateSubtitlePlanFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && privateSubtitlePlanPath(info) && info.Sys().(*syscall.Stat_t).Nlink == 1
}

func lockSubtitlePlanWriter(root *os.Root, create bool) *os.File {
	info, err := root.Lstat(subtitlePlanDiskLock)
	if (err == nil && !privateSubtitlePlanFile(info)) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		return nil
	}
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	lock, err := root.OpenFile(subtitlePlanDiskLock, flags, 0600)
	if err != nil {
		return nil
	}
	info, err = lock.Stat()
	if err != nil || !privateSubtitlePlanFile(info) || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		_ = lock.Close()
		return nil
	}
	return lock
}

func subtitlePlanKeyDigest(key subtitleFileKey) ([sha256.Size]byte, bool) {
	const infoHashBytes = 20
	var identity [infoHashBytes + 8 + 8]byte
	hash := library.CanonicalHash(key.hash)
	if len(hash) != 2*infoHashBytes || key.fileID <= 0 || key.size < 0 {
		return [sha256.Size]byte{}, false
	}
	if _, err := hex.Decode(identity[:infoHashBytes], []byte(hash)); err != nil {
		return [sha256.Size]byte{}, false
	}
	binary.BigEndian.PutUint64(identity[infoHashBytes:], uint64(key.fileID))
	binary.BigEndian.PutUint64(identity[infoHashBytes+8:], uint64(key.size))
	return sha256.Sum256(identity[:]), true
}

// Legacy records remain readable in their original slots for rollback. Reading
// one checks the full digest, so a different identity in the slot is a miss.
func subtitlePlanSlotName(digest [sha256.Size]byte) string {
	return hex.EncodeToString(digest[:2])
}

func subtitlePlanRecordName(digest [sha256.Size]byte) string {
	return hex.EncodeToString(digest[:])
}

func subtitlePlanRecordPath(digest [sha256.Size]byte) string {
	name := subtitlePlanRecordName(digest)
	return filepath.Join(subtitlePlanDiskLayout, name[:2], name)
}

func (d *subtitlePlanDisk) openShard(digest [sha256.Size]byte, create bool) (*os.Root, error) {
	v2, err := openSubtitlePlanDir(d.root, subtitlePlanDiskLayout, create)
	if err != nil {
		return nil, err
	}
	defer func() { _ = v2.Close() }()
	return openSubtitlePlanDir(v2, hex.EncodeToString(digest[:1]), create)
}

func subtitlePlanRecord(digest [sha256.Size]byte, payload []byte) []byte {
	record := make([]byte, 0, subtitlePlanDiskHeaderSize+len(payload)+sha256.Size)
	record = append(record, subtitlePlanDiskMagic...)
	record = append(record, digest[:]...)
	record = append(record, payload...)
	checksum := sha256.Sum256(record)
	return append(record, checksum[:]...)
}

func (d *subtitlePlanDisk) load(ctx context.Context, key subtitleFileKey) (projection *mkvfilter.Projection, hit bool) {
	if d == nil || ctx.Err() != nil || d.ctx.Err() != nil {
		return nil, false
	}
	digest, ok := subtitlePlanKeyDigest(key)
	if !ok {
		return nil, false
	}
	defer func() {
		outcome := subtitleCacheMiss
		if hit {
			outcome = subtitleCacheHit
		}
		subtitleMetrics.cache[subtitleDisk][outcome].Add(1)
	}()
	// A stalled filesystem syscall cannot observe cancellation. Keep it
	// off the FUSE path and treat a saturated queue or slow lookup as a miss.
	ctx, cancel := context.WithTimeout(ctx, subtitlePlanDiskLookupLimit)
	defer cancel()
	result := d.request(subtitlePlanDiskJob{ctx: ctx, digest: digest, size: key.size, read: true}, false)
	return result.projection, result.hit
}

// lookupStored is for maintenance. Unlike the FUSE load, a saturated queue
// waits on the caller's context and I/O or cancellation return an error.
func (d *subtitlePlanDisk) lookupStored(ctx context.Context, key subtitleFileKey) (*mkvfilter.Projection, bool, error) {
	digest, ok := subtitlePlanKeyDigest(key)
	if !ok {
		return nil, false, errSubtitlePlanDiskUnsupported
	}
	result := d.request(subtitlePlanDiskJob{ctx: ctx, digest: digest, size: key.size, read: true}, true)
	return result.projection, result.hit, result.err
}

// persistVerified waits for a verified plan to be present and readable. The
// caller provides the immutable result of a verified preparation, including a
// nil projection when there are no edits.
func (d *subtitlePlanDisk) persistVerified(ctx context.Context, key subtitleFileKey, projection *mkvfilter.Projection) error {
	return d.persistVerifiedIf(ctx, key, projection, nil)
}

// persistVerifiedIf adds a final admission check immediately before a new
// record is published. Only a short local check belongs here. It must not
// take playback, library or worker locks, or call the disk cache again.
func (d *subtitlePlanDisk) persistVerifiedIf(ctx context.Context, key subtitleFileKey, projection *mkvfilter.Projection, beforePublish func(context.Context) error) error {
	digest, ok := subtitlePlanKeyDigest(key)
	if !ok {
		return errSubtitlePlanDiskUnsupported
	}
	job := subtitlePlanDiskJob{ctx: ctx, digest: digest, size: key.size, projection: projection, beforePublish: beforePublish}
	return d.request(job, true).err
}

func (d *subtitlePlanDisk) request(job subtitlePlanDiskJob, wait bool) subtitlePlanDiskResult {
	ctx := job.ctx
	job.reply = make(chan subtitlePlanDiskResult, 1)
	if err := d.submit(ctx, job, wait); err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	select {
	case result := <-job.reply:
		if ctx.Err() == nil && d.ctx.Err() == nil {
			return result
		}
	case <-ctx.Done():
	case <-d.ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	return subtitlePlanDiskResult{err: errSubtitlePlanDiskUnavailable}
}

func (d *subtitlePlanDisk) submit(ctx context.Context, job subtitlePlanDiskJob, wait bool) error {
	if d == nil || d.ctx.Err() != nil {
		return errSubtitlePlanDiskUnavailable
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !wait {
		select {
		case d.jobs <- job:
			return nil
		default:
			return errSubtitlePlanDiskQueueFull
		}
	}
	select {
	case d.jobs <- job:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-d.ctx.Done():
		return errSubtitlePlanDiskUnavailable
	}
}

func (d *subtitlePlanDisk) read(ctx context.Context, digest [sha256.Size]byte, size int64) subtitlePlanDiskResult {
	if err := d.ctx.Err(); err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	shard, err := d.openShard(digest, false)
	var current subtitlePlanDiskResult
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		current.err = err
	}
	if shard != nil {
		current = readSubtitlePlan(ctx, shard, subtitlePlanRecordName(digest), digest, size)
		_ = shard.Close()
		if current.hit {
			return current
		}
	}
	legacy := readSubtitlePlan(ctx, d.root, subtitlePlanSlotName(digest), digest, size)
	if legacy.hit || legacy.err != nil {
		return legacy
	}
	return current
}

func readSubtitlePlan(ctx context.Context, root *os.Root, name string, digest [sha256.Size]byte, size int64) subtitlePlanDiskResult {
	if err := ctx.Err(); err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return subtitlePlanDiskResult{}
	}
	if err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	if !privateSubtitlePlanFile(info) || info.Size() > subtitlePlanDiskRecordLimit {
		return subtitlePlanDiskResult{}
	}
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	if !privateSubtitlePlanFile(info) || info.Size() > subtitlePlanDiskRecordLimit {
		return subtitlePlanDiskResult{}
	}
	record, err := io.ReadAll(io.LimitReader(f, subtitlePlanDiskRecordLimit+1))
	if err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	if err := ctx.Err(); err != nil {
		return subtitlePlanDiskResult{err: err}
	}
	if len(record) < subtitlePlanDiskHeaderSize+sha256.Size || len(record) > subtitlePlanDiskRecordLimit ||
		!bytes.Equal(record[len(subtitlePlanDiskMagic):subtitlePlanDiskHeaderSize], digest[:]) {
		return subtitlePlanDiskResult{}
	}
	legacy := bytes.HasPrefix(record, []byte(subtitlePlanDiskLegacyMagic))
	if !legacy && !bytes.HasPrefix(record, []byte(subtitlePlanDiskMagic)) {
		return subtitlePlanDiskResult{}
	}
	bodyEnd := len(record) - sha256.Size
	checksum := sha256.Sum256(record[:bodyEnd])
	if !bytes.Equal(checksum[:], record[bodyEnd:]) {
		return subtitlePlanDiskResult{}
	}
	payload := record[subtitlePlanDiskHeaderSize:bodyEnd]
	if legacy {
		projection, hit := mkvfilter.DecodeLegacyCachedProjection(payload, size)
		return subtitlePlanDiskResult{projection: projection, hit: hit}
	}
	projection, hit := mkvfilter.DecodeCachedProjection(payload, size)
	return subtitlePlanDiskResult{projection: projection, hit: hit}
}

// save enqueues only immutable successful plans. A busy writer may skip a save
// so subtitle presentation never waits for disk space or fsync.
func (d *subtitlePlanDisk) save(key subtitleFileKey, p *mkvfilter.Projection) {
	if d == nil || d.ctx.Err() != nil {
		return
	}
	digest, ok := subtitlePlanKeyDigest(key)
	if !ok {
		return
	}
	job := subtitlePlanDiskJob{digest: digest, size: key.size, projection: p, ctx: d.ctx}
	if err := d.submit(d.ctx, job, false); errors.Is(err, errSubtitlePlanDiskQueueFull) {
		subtitleMetrics.writeFailures[subtitleWriteQueueFull].Add(1)
	}
}

func (d *subtitlePlanDisk) work(read func(context.Context, [sha256.Size]byte, int64) subtitlePlanDiskResult) {
	for d.ctx.Err() == nil {
		select {
		case <-d.ctx.Done():
			return
		case job := <-d.jobs:
			if d.ctx.Err() != nil {
				return
			}
			if job.barrier != nil {
				close(job.barrier)
				continue
			}
			if job.ctx.Err() != nil {
				continue
			}
			var result subtitlePlanDiskResult
			if job.read {
				result = read(job.ctx, job.digest, job.size)
			} else {
				result.err = d.saveRecord(job)
				noteSubtitlePlanWrite(result.err)
			}
			if job.reply != nil {
				job.reply <- result
			}
		}
	}
}

func noteSubtitlePlanWrite(err error) {
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, errSubtitlePlanDiskAdmission):
	case errors.Is(err, errSubtitlePlanDiskFull):
		subtitleMetrics.writeFailures[subtitleWriteQuotaFull].Add(1)
	case errors.Is(err, errSubtitlePlanDiskUnsupported):
		subtitleMetrics.writeFailures[subtitleWriteUnsupported].Add(1)
	default:
		subtitleMetrics.writeFailures[subtitleWriteIO].Add(1)
	}
}

func (d *subtitlePlanDisk) saveRecord(job subtitlePlanDiskJob) error {
	payload, ok := mkvfilter.EncodeCachedProjection(job.projection, job.size)
	if !ok || len(payload)+subtitlePlanDiskHeaderSize+sha256.Size > subtitlePlanDiskRecordLimit {
		return errSubtitlePlanDiskUnsupported
	}
	// A retained legacy record is a durable hit too. Do not duplicate its
	// allocation just to move it to the newer layout.
	current := d.read(job.ctx, job.digest, job.size)
	if current.hit || current.err != nil {
		return current.err
	}
	if d.inventory == nil {
		return errSubtitlePlanDiskUnavailable
	}
	if d.inventory.unit > d.quota-d.inventory.stats.bytes {
		return errSubtitlePlanDiskFull
	}
	// A publish can allocate two new directories and a staging record.
	// The old record, if any, is still present in the filesystem sample.
	finish, ok := d.guard.ReservePlan(16 << 10)
	if !ok {
		return errSubtitlePlanDiskFull
	}
	settled := false
	defer func() { finish(settled) }()
	shard, err := d.openShard(job.digest, true)
	if err != nil {
		return err
	}
	defer func() { _ = shard.Close() }()
	record := subtitlePlanRecord(job.digest, payload)
	if err := d.write(job.ctx, shard, job.digest, record, job.beforePublish); err != nil {
		return err
	}
	settled = true // write syncs the record before the atomic rename
	if job.reply != nil {
		result := readSubtitlePlan(job.ctx, shard, subtitlePlanRecordName(job.digest), job.digest, job.size)
		if result.err != nil {
			return result.err
		}
		if !result.hit {
			return errSubtitlePlanDiskReadback
		}
	}
	return nil
}

// write publishes through one exclusive staging file under the writer lock.
// An interrupted write or a failed rename leaves any old record intact.
func (d *subtitlePlanDisk) write(ctx context.Context, shard *os.Root, digest [sha256.Size]byte, record []byte, beforePublish func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}
	f, err := d.root.OpenFile(subtitlePlanDiskStage, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return err
	}
	i := d.inventory
	i.set(subtitlePlanDiskStage, i.unit)
	d.publishInventory()
	defer func() {
		if err := d.root.Remove(subtitlePlanDiskStage); err == nil || errors.Is(err, os.ErrNotExist) {
			i.set(subtitlePlanDiskStage, 0)
			d.publishInventory()
		}
	}()
	defer func() {
		if f != nil {
			_ = f.Close()
		}
	}()
	if _, err := f.Write(record); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	charge := i.charge(info)
	i.set(subtitlePlanDiskStage, charge)
	if i.stats.bytes > d.quota {
		return errSubtitlePlanDiskFull
	}
	err = f.Close()
	f = nil
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}
	// Publish into the checked shard, through directory descriptors, so a
	// concurrent path replacement cannot redirect the rename through a link.
	sourceDir, err := d.root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = sourceDir.Close() }()
	destDir, err := shard.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = destDir.Close() }()
	if beforePublish != nil {
		if err := checkSubtitlePlanAdmission(ctx, beforePublish); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}
	if err := unix.Renameat(int(sourceDir.Fd()), subtitlePlanDiskStage, int(destDir.Fd()), subtitlePlanRecordName(digest)); err != nil {
		return err
	}
	i.set(subtitlePlanDiskStage, 0)
	i.set(subtitlePlanRecordPath(digest), charge)
	d.publishInventory()
	return nil
}

func checkSubtitlePlanAdmission(ctx context.Context, check func(context.Context) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if recover() != nil {
			err = errSubtitlePlanDiskAdmission
		}
	}()
	if err := check(ctx); err != nil {
		return errors.Join(errSubtitlePlanDiskAdmission, err)
	}
	return nil
}

// drain waits for writes already queued before the barrier. Canceling the
// mount instead stops the writer and may discard pending cache writes.
func (d *subtitlePlanDisk) drain(ctx context.Context) bool {
	if d == nil {
		return true
	}
	if d.ctx.Err() != nil {
		return false
	}
	barrier := make(chan struct{})
	select {
	case d.jobs <- subtitlePlanDiskJob{barrier: barrier}:
	case <-ctx.Done():
		return false
	case <-d.done:
		return false
	}
	select {
	case <-barrier:
		return true
	case <-ctx.Done():
		return false
	case <-d.done:
		return false
	}
}

func (d *subtitlePlanDisk) wait(ctx context.Context) bool {
	if d == nil {
		return true
	}
	select {
	case <-d.done:
		return true
	case <-ctx.Done():
		return false
	}
}
