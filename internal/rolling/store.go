// Package rolling stores disposable, verified eviction ranges. Only anonymous
// payload files are used. The write budget is the sole durable state.
package rolling

import (
	"cmp"
	"errors"
	"hash/crc32"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	TotalBytes = 4 << 30
	FileBytes  = 1 << 30
	chunkBytes = 4 << 20
	blockBytes = 64 << 10
	maxChunks  = 2048
	maxPending = 64
)

type Key struct {
	Path, Hash string
	Generation uint64
	File       int
	Size       int64
}

type Stats struct {
	WritesBlocked                                       bool // History persistence failed. Published hits remain readable.
	UsedBytes, PendingBytes, WrittenBytes24h            int64
	HitsBytes, Misses, SavedBytes, SkippedBytes, Errors int64
}

type chunk struct {
	key        Key
	start, end int64
	dead       bool
	// Immutable once published, even when a concurrent close interrupts IO.
	file   *os.File
	checks []uint32
}

func (c *chunk) size() int64 { return c.end - c.start }

type Store struct {
	disk     disk
	verify   func(Key, int64, []byte) bool
	free     func(int) int64
	jobs     chan *chunk
	done     chan struct{}
	closeErr error

	mu             sync.Mutex
	dirty          bool
	closed, failed bool
	chunks         map[Key][]*chunk
	count, pending int
	reserved       int64 // Includes detached files until their descriptors are closed.
	budget         budget
	stats          Stats
	busy           atomic.Int64
}

// OpenPinned takes its own reference to the caller's validated mount.
// verify may only copy still-resident, verified bytes into the provided slice.
func OpenPinned(dir *os.File, verify func(Key, int64, []byte) bool) (*Store, error) {
	if dir == nil || verify == nil {
		return nil, errUnsafe
	}
	s := &Store{
		verify: verify, free: freeBytes, chunks: make(map[Key][]*chunk),
		jobs: make(chan *chunk, maxChunks), done: make(chan struct{}),
	}
	b, err := s.disk.open(dir)
	if err != nil {
		return nil, errors.Join(err, s.disk.close())
	}
	s.budget = b
	go s.run()
	return s, nil
}

func admit(total, file, written, size int64) bool {
	return size > 0 && size <= TotalBytes-total && size <= FileBytes-file && size <= DailyBytes-written
}

// Offer never waits for a slot, disk, verification, or a busy store lock.
// Prefer the beginning of a displaced range. Skip overlaps and excess work.
func (s *Store) Offer(k Key, start, end int64) {
	if start < 0 || start >= end || end > k.Size || k.File < 0 || k.Hash == "" || k.Path == "" {
		return
	}
	if !s.mu.TryLock() {
		s.busy.Add(end - start)
		return
	}
	defer s.mu.Unlock()
	// Reads use the full key, but aliases and generations share one
	// allowance until remove releases their reservations after close.
	var file int64
	for key, chunks := range s.chunks {
		if key.File != k.File || !strings.EqualFold(key.Hash, k.Hash) {
			continue
		}
		for _, c := range chunks {
			file += c.size()
		}
	}
	written := s.budget.used(currentHour())
	for start < end {
		n := min(end-start, chunkBytes)
		if s.closed || s.failed || s.pending >= maxPending || s.count >= maxChunks || !admit(s.reserved, file, written+s.stats.PendingBytes, n) {
			s.stats.SkippedBytes += end - start
			return
		}
		chunks := s.chunks[k]
		i, _ := slices.BinarySearchFunc(chunks, start, func(c *chunk, x int64) int {
			return cmp.Compare(c.start, x)
		})
		if i > 0 && chunks[i-1].end > start || i < len(chunks) && chunks[i].start < start+n {
			s.stats.SkippedBytes += n
		} else {
			c := &chunk{key: k, start: start, end: start + n}
			s.chunks[k] = slices.Insert(chunks, i, c)
			s.count++
			s.pending++
			s.reserved += n
			file += n
			s.stats.PendingBytes += n
			s.jobs <- c
		}
		start += n
	}
}

// Each chunk has at most one queued job. Pending entries are cancelled in
// place. Published files retire on the writer, never on a playback thread.
func (s *Store) retire(c *chunk) {
	if c.dead {
		return
	}
	c.dead = true
	if c.file != nil {
		s.stats.UsedBytes -= c.size()
		s.jobs <- c
	}
}

func (s *Store) remove(c *chunk) {
	chunks := s.chunks[c.key]
	i := slices.Index(chunks, c)
	if len(chunks) == 1 {
		delete(s.chunks, c.key)
	} else {
		s.chunks[c.key] = slices.Delete(chunks, i, i+1)
	}
	s.reserved -= c.size()
	s.count--
}

// Forget invalidates both readable and in-flight ranges before returning.
func (s *Store) Forget(k Key) { s.Trim(k, k.Size) }

// Trim retires fully consumed ranges. Also cancel pending work that would
// write a now-consumed prefix.
func (s *Store) Trim(k Key, before int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.chunks[k] {
		if c.end <= before || c.file == nil && c.start < before {
			s.retire(c)
		}
	}
}

func (s *Store) Bytes(k Key) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, c := range s.chunks[k] {
		if c.file != nil && !c.dead {
			n += c.size()
		}
	}
	return n
}

func (s *Store) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats
	st.WritesBlocked = s.failed
	st.WrittenBytes24h = s.budget.used(currentHour())
	st.SkippedBytes += s.busy.Load()
	return st
}

func (s *Store) Close() error {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		for _, chunks := range s.chunks {
			for _, c := range chunks {
				s.retire(c)
			}
		}
		close(s.jobs)
	}
	s.mu.Unlock()
	<-s.done
	return s.closeErr
}

func (s *Store) run() {
	defer close(s.done)
	buf := make([]byte, chunkBytes)
	for c := range s.jobs {
		if c.file != nil {
			err := c.file.Close()
			s.mu.Lock()
			if err != nil {
				s.stats.Errors++
			}
			s.remove(c)
			s.mu.Unlock()
			continue
		}
		s.fill(c, buf[:c.size()])
	}
	if !s.failed && s.dirty {
		s.closeErr = s.disk.persist(s.budget)
	}
	s.closeErr = errors.Join(s.closeErr, s.disk.close())
}

func (s *Store) active(c *chunk) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !c.dead && !s.failed
}

func (s *Store) fill(c *chunk, buf []byte) {
	var f *os.File
	var checks []uint32
	var err error
	if s.active(c) && s.verify(c.key, c.start, buf) && s.active(c) {
		checks = checksum(buf)
		f, err = s.write(c, buf)
	}
	s.mu.Lock()
	if err != nil {
		s.stats.Errors++
	}
	s.pending--
	s.stats.PendingBytes -= c.size()
	if f != nil && !c.dead {
		c.file, c.checks = f, checks
		s.stats.UsedBytes += c.size()
		s.stats.SavedBytes += c.size()
	} else {
		s.stats.SkippedBytes += c.size()
		if f != nil {
			s.mu.Unlock()
			err = f.Close()
			s.mu.Lock()
			if err != nil {
				s.stats.Errors++
			}
		}
		s.remove(c)
	}
	s.mu.Unlock()
}

func checksum(buf []byte) []uint32 {
	sums := make([]uint32, 0, (len(buf)+blockBytes-1)/blockBytes)
	for len(buf) > 0 {
		n := min(len(buf), blockBytes)
		sums = append(sums, crc32.ChecksumIEEE(buf[:n]))
		buf = buf[n:]
	}
	return sums
}

// The sole writer durably reserves the entire payload before a write, even
// if only part of it succeeds. A later reservation (or graceful close) folds
// this charge into the completion hour.
func (s *Store) write(c *chunk, buf []byte) (*os.File, error) {
	fd := int(s.disk.dir.Fd())
	if free := s.free(fd); free < floorBytes+c.size() {
		if free < 0 {
			return nil, errUnsafe
		}
		return nil, nil
	}
	s.mu.Lock()
	b := s.budget
	s.mu.Unlock()
	now := currentHour()
	if now < b.Last || b.used(now) > DailyBytes-c.size() {
		return nil, nil
	}
	b.charge(now, 0)
	b.InFlight = c.size()
	if err := s.disk.persist(b); err != nil {
		s.mu.Lock()
		s.failed = true
		s.mu.Unlock()
		return nil, err
	}
	s.dirty = true
	f, err := s.disk.anonymous()
	if err != nil {
		return nil, err
	}
	if !s.active(c) || s.free(fd) < floorBytes+c.size() {
		return nil, f.Close()
	}
	_, err = f.Write(buf)
	s.mu.Lock()
	s.budget.charge(currentHour(), c.size())
	s.mu.Unlock()
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}
