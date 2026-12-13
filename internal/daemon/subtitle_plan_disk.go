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
	"syscall"
	"time"

	"flodni/internal/library"
	"flodni/internal/mkvfilter"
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
	subtitlePlanDiskMagic      = "FLODNI\x01"
	subtitlePlanDiskHeaderSize = len(subtitlePlanDiskMagic) + sha256.Size
)

type subtitlePlanDisk struct {
	ctx  context.Context
	root *os.Root
	jobs chan subtitlePlanDiskJob
	done chan struct{}
}

type subtitlePlanDiskJob struct {
	digest     [sha256.Size]byte
	size       int64
	projection *mkvfilter.Projection
	barrier    chan struct{}
	lookupCtx  context.Context
	lookup     chan subtitlePlanDiskResult
}

type subtitlePlanDiskResult struct {
	projection *mkvfilter.Projection
	hit        bool
}

func newSubtitlePlanDisk(ctx context.Context, warmupDir string) *subtitlePlanDisk {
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
	if err != nil || rootErr != nil || os.SameFile(info, fsRoot) {
		return nil
	}
	if err := warmup.Mkdir(subtitlePlanDiskDir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil
	}
	dirInfo, err := warmup.Lstat(subtitlePlanDiskDir)
	if err != nil || !dirInfo.IsDir() || !privateSubtitlePlanPath(dirInfo) {
		return nil
	}
	root, err := warmup.OpenRoot(subtitlePlanDiskDir)
	if err != nil {
		return nil
	}
	info, err = root.Stat(".")
	if err != nil || !os.SameFile(dirInfo, info) || !privateSubtitlePlanPath(info) {
		_ = root.Close()
		return nil
	}
	lock := lockSubtitlePlanWriter(root)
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
		ctx: ctx, root: root, jobs: make(chan subtitlePlanDiskJob, subtitlePlanDiskQueueLimit), done: make(chan struct{}),
	}
	go func() {
		defer close(disk.done)
		defer func() { _ = disk.root.Close() }()
		defer func() { _ = lock.Close() }()
		disk.work(disk.read)
	}()
	return disk
}

func privateSubtitlePlanPath(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0077 == 0
}

func privateSubtitlePlanFile(info os.FileInfo) bool {
	return info.Mode().IsRegular() && privateSubtitlePlanPath(info) && info.Sys().(*syscall.Stat_t).Nlink == 1
}

func lockSubtitlePlanWriter(root *os.Root) *os.File {
	info, err := root.Lstat(subtitlePlanDiskLock)
	if (err == nil && !privateSubtitlePlanFile(info)) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		return nil
	}
	lock, err := root.OpenFile(subtitlePlanDiskLock, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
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

// The first 16 digest bits choose one of 65,536 fixed slots. The complete
// digest in the record turns any slot collision into an ordinary miss.
func subtitlePlanSlotName(digest [sha256.Size]byte) string {
	return hex.EncodeToString(digest[:2])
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
	reply := make(chan subtitlePlanDiskResult, 1)
	select {
	case d.jobs <- subtitlePlanDiskJob{digest: digest, size: key.size, lookupCtx: ctx, lookup: reply}:
	default:
		return nil, false
	}
	select {
	case result := <-reply:
		if ctx.Err() == nil && d.ctx.Err() == nil {
			return result.projection, result.hit
		}
	case <-ctx.Done():
	case <-d.ctx.Done():
	}
	return nil, false
}

func (d *subtitlePlanDisk) read(ctx context.Context, digest [sha256.Size]byte, size int64) (*mkvfilter.Projection, bool) {
	name := subtitlePlanSlotName(digest)
	info, err := d.root.Lstat(name)
	if err != nil || ctx.Err() != nil || d.ctx.Err() != nil || !privateSubtitlePlanFile(info) {
		return nil, false
	}
	f, err := d.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err = f.Stat()
	if err != nil || ctx.Err() != nil || d.ctx.Err() != nil || !privateSubtitlePlanFile(info) || info.Size() > subtitlePlanDiskRecordLimit {
		return nil, false
	}
	record, err := io.ReadAll(io.LimitReader(f, subtitlePlanDiskRecordLimit+1))
	if err != nil || ctx.Err() != nil || d.ctx.Err() != nil ||
		len(record) < subtitlePlanDiskHeaderSize+sha256.Size || len(record) > subtitlePlanDiskRecordLimit ||
		!bytes.HasPrefix(record, []byte(subtitlePlanDiskMagic)) ||
		!bytes.Equal(record[len(subtitlePlanDiskMagic):subtitlePlanDiskHeaderSize], digest[:]) {
		return nil, false
	}
	bodyEnd := len(record) - sha256.Size
	checksum := sha256.Sum256(record[:bodyEnd])
	if !bytes.Equal(checksum[:], record[bodyEnd:]) {
		return nil, false
	}
	return mkvfilter.DecodeCachedProjection(record[subtitlePlanDiskHeaderSize:bodyEnd], size)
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
	select {
	case d.jobs <- subtitlePlanDiskJob{digest: digest, size: key.size, projection: p}:
	default:
		subtitleMetrics.writeFailures[subtitleWriteQueueFull].Add(1)
	}
}

func (d *subtitlePlanDisk) work(read func(context.Context, [sha256.Size]byte, int64) (*mkvfilter.Projection, bool)) {
	for d.ctx.Err() == nil {
		select {
		case <-d.ctx.Done():
			return
		case job := <-d.jobs:
			if d.ctx.Err() != nil {
				return
			}
			switch {
			case job.barrier != nil:
				close(job.barrier)
			case job.lookup != nil:
				if job.lookupCtx.Err() == nil {
					projection, hit := read(job.lookupCtx, job.digest, job.size)
					job.lookup <- subtitlePlanDiskResult{projection: projection, hit: hit}
				}
			default:
				payload, ok := mkvfilter.EncodeCachedProjection(job.projection, job.size)
				if ok && len(payload)+subtitlePlanDiskHeaderSize+sha256.Size <= subtitlePlanDiskRecordLimit {
					d.write(subtitlePlanSlotName(job.digest), subtitlePlanRecord(job.digest, payload))
				} else {
					subtitleMetrics.writeFailures[subtitleWriteUnsupported].Add(1)
				}
			}
		}
	}
}

// write publishes through one exclusive staging file under the writer lock.
// An interrupted write or a failed rename leaves any old record intact.
func (d *subtitlePlanDisk) write(name string, record []byte) {
	if d.ctx.Err() != nil {
		return
	}
	f, err := d.root.OpenFile(subtitlePlanDiskStage, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		subtitleMetrics.writeFailures[subtitleWriteIO].Add(1)
		return
	}
	defer func() { _ = d.root.Remove(subtitlePlanDiskStage) }()
	if _, err := f.Write(record); err != nil || d.ctx.Err() != nil {
		_ = f.Close()
		if err != nil {
			subtitleMetrics.writeFailures[subtitleWriteIO].Add(1)
		}
		return
	}
	err = f.Sync()
	if closeErr := f.Close(); err != nil || closeErr != nil {
		subtitleMetrics.writeFailures[subtitleWriteIO].Add(1)
		return
	}
	if d.ctx.Err() != nil {
		return
	}
	// Only the writer touches the stage; a reader sees the old record or
	// the new one. Cache entries can be rebuilt after a crash.
	if err := d.root.Rename(subtitlePlanDiskStage, name); err != nil {
		subtitleMetrics.writeFailures[subtitleWriteIO].Add(1)
	}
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
