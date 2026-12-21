// Package usenetcache stores disposable ciphertext or plain Usenet edge windows.
package usenetcache

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"flodni/internal/warmup"
)

const (
	maxData   = (4 << 20) + 32
	readWait  = 40 * time.Millisecond
	saveWait  = time.Second
	queueSize = 4
)

var (
	errUnavailable = errors.New("Usenet edge cache storage unavailable")
	errBusy        = errors.New("Usenet edge cache already open")
)

// Stats reports allocated record and staging bytes and lifetime operations.
type Stats struct {
	UsedBytes, LimitBytes                              int64
	Hits, Misses, Writes, Refusals, Evictions, Corrupt uint64
}

type allocationGuard interface {
	MatchesUsenetIndex(*os.File) bool
	ReserveUsenetMedia(int64) (func(bool), bool)
}

type record struct {
	offset int64
	data   []byte
}

type jobKind uint8

const (
	loadJob jobKind = iota
	saveJob
	canSaveJob
	quotaJob
)

type job struct {
	ctx    context.Context
	kind   jobKind
	key    [32]byte
	record record
	length int64
	resize func(context.Context)
	done   chan result
}

type result struct {
	record
	ok bool
}

// Store owns a single disk worker so slow I/O cannot accumulate workers or
// block callers beyond their cache wait budget.
type Store struct {
	disk     *diskStore
	jobs     chan job
	stop     chan struct{}
	done     chan struct{}
	shutdown sync.Once
	closeErr error

	used      atomic.Int64
	hits      atomic.Uint64
	misses    atomic.Uint64
	writes    atomic.Uint64
	refusals  atomic.Uint64
	evictions atomic.Uint64
	corrupt   atomic.Uint64
}

// Open pins the existing guarded index and opens its private cache subdirectory.
func Open(indexDir string, quotaBytes int64, guard *warmup.AllocationGuard) (*Store, error) {
	if guard == nil {
		return nil, errUnavailable
	}
	return openStore(indexDir, quotaBytes, guard)
}

func openStore(indexDir string, quotaBytes int64, guard allocationGuard) (*Store, error) {
	store := &Store{jobs: make(chan job, queueSize), stop: make(chan struct{}), done: make(chan struct{})}
	disk, err := openDisk(indexDir, quotaBytes, guard, store)
	if err != nil {
		return nil, err
	}
	store.disk = disk
	go store.run()
	return store, nil
}

func (s *Store) run() {
	defer func() {
		s.closeErr = s.disk.close()
		close(s.done)
	}()
	for {
		select {
		case <-s.stop:
			return
		default:
		}
		select {
		case <-s.stop:
			return
		case req := <-s.jobs:
			if req.ctx.Err() != nil {
				continue
			}
			switch req.kind {
			case quotaJob:
				req.resize(req.ctx)
				req.done <- result{}
			case saveJob:
				req.done <- result{ok: s.disk.save(req.ctx, req.key, req.record)}
			case canSaveJob:
				req.done <- result{ok: s.disk.canSave(req.ctx, req.key, req.record.offset, req.length)}
			default:
				item, ok := s.disk.load(req.key)
				req.done <- result{record: item, ok: ok}
			}
		}
	}
}

func (s *Store) request(ctx context.Context, req job, wait time.Duration) result {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if ctx.Err() != nil {
		return result{}
	}
	req.ctx, req.done = ctx, make(chan result, 1)
	select {
	case <-s.stop:
		return result{}
	default:
	}
	select {
	case s.jobs <- req:
	default:
		return result{}
	}
	select {
	case received := <-req.done:
		return received
	case <-ctx.Done():
		return result{}
	case <-s.stop:
		return result{}
	}
}

// Load returns immutable bytes from an intact cached record.
func (s *Store) Load(ctx context.Context, key [32]byte) (offset int64, data []byte, ok bool) {
	if found := s.request(ctx, job{key: key}, readWait); found.ok {
		s.hits.Add(1)
		return found.offset, found.data, true
	}
	s.misses.Add(1)
	return 0, nil, false
}

// Save accepts immutable bytes. True means the record was stored or already
// covered. A save interrupted during publication may still become visible.
func (s *Store) Save(ctx context.Context, key [32]byte, offset int64, data []byte) bool {
	if validRange(offset, int64(len(data))) && s.request(ctx, job{kind: saveJob, key: key, record: record{offset, data}}, saveWait).ok {
		return true
	}
	s.refusals.Add(1)
	return false
}

// CanSave reports whether a future save could fit without staging any data
// or evicting records. The result is advisory. Save still checks the target
// and reserves the actual allocation under the worker.
func (s *Store) CanSave(ctx context.Context, key [32]byte, offset, length int64) bool {
	if s == nil || s.disk == nil || !validRange(offset, length) {
		return false
	}
	req := job{kind: canSaveJob, key: key, record: record{offset: offset}, length: length}
	return s.request(ctx, req, readWait).ok && ctx.Err() == nil
}

// SetSharedQuota transfers capacity on the disk worker, serialized with saves.
// Only reclaim may remove records, and only while playback stays idle. A
// partial trim never releases quota until the full target has been reached.
func (s *Store) SetSharedQuota(limit int64, reclaim bool, busy func() bool) bool {
	if s == nil || s.disk == nil || limit <= 0 {
		return false
	}
	var commit sync.Once
	var applied bool
	resize := func(ctx context.Context) {
		if !s.disk.prepareQuota(ctx, limit, reclaim, busy) {
			return
		}
		commit.Do(func() {
			if ctx.Err() == nil {
				s.disk.limit.Store(limit)
				applied = true
			}
		})
	}
	s.request(context.Background(), job{kind: quotaJob, resize: resize}, saveWait)
	// Seal a timed-out request or observe a racing commit. The controller
	// must never lend these same bytes after a late expansion.
	commit.Do(func() {})
	return applied
}

// Close stops accepting jobs and waits briefly for the current I/O. If the
// kernel is stalled, the worker retains the directory lock until I/O returns.
func (s *Store) Close() error {
	s.shutdown.Do(func() { close(s.stop) })
	select {
	case <-s.done:
		return s.closeErr
	case <-time.After(readWait):
		return context.DeadlineExceeded
	}
}

func (s *Store) Stats() Stats {
	return Stats{
		UsedBytes: s.used.Load(), LimitBytes: s.disk.limit.Load(),
		Hits: s.hits.Load(), Misses: s.misses.Load(), Writes: s.writes.Load(),
		Refusals: s.refusals.Load(), Evictions: s.evictions.Load(), Corrupt: s.corrupt.Load(),
	}
}
