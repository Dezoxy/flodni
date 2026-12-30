package rolling

import "hash/crc32"

// CoveredRun returns the number of consecutive published bytes in [off,limit).
// It consults only memory. ReadAt still checks the payload before use.
func (s *Store) CoveredRun(k Key, off, limit int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, _ := s.coverage(k, off, limit, false)
	return n
}

func (s *Store) coverage(k Key, off, limit int64, collect bool) (int64, []*chunk) {
	if off < 0 || limit <= off {
		return 0, nil
	}
	var chunks []*chunk
	pos := off
	for _, c := range s.chunks[k] {
		if c.end <= pos {
			continue
		}
		if c.start > pos || c.dead || c.file == nil {
			break
		}
		if collect {
			chunks = append(chunks, c)
		}
		pos = min(limit, c.end)
		if pos == limit {
			break
		}
	}
	return pos - off, chunks
}

// ReadAt returns true only for a complete, verified hit. On a miss, the
// caller must discard dst. No filesystem operation holds the store lock.
func (s *Store) ReadAt(k Key, off int64, dst []byte) bool {
	n := int64(len(dst))
	s.mu.Lock()
	if off < 0 || n <= 0 || off > k.Size-n {
		s.stats.Misses++
		s.mu.Unlock()
		return false
	}
	covered, chunks := s.coverage(k, off, off+n, true)
	if covered != n {
		s.stats.Misses++
		s.mu.Unlock()
		return false
	}
	s.mu.Unlock()
	var bad *chunk
	var scratch [blockBytes]byte
	for _, c := range chunks {
		want := min(c.end-off, int64(len(dst)))
		if !c.read(off-c.start, dst[:want], scratch[:]) {
			bad = c
			break
		}
		off += want
		dst = dst[want:]
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if bad != nil && !bad.dead {
		s.stats.Errors++
		s.retire(bad)
	}
	for _, c := range chunks {
		if c.dead {
			s.stats.Misses++
			return false
		}
	}
	s.stats.HitsBytes += n
	return true
}

func (c *chunk) read(pos int64, dst, scratch []byte) bool {
	for len(dst) > 0 {
		i := pos / blockBytes
		base := i * blockBytes
		buf := scratch[:min(c.size()-base, blockBytes)]
		if _, err := c.file.ReadAt(buf, base); err != nil || crc32.ChecksumIEEE(buf) != c.checks[i] {
			return false
		}
		n := copy(dst, buf[pos-base:])
		pos += int64(n)
		dst = dst[n:]
	}
	return true
}
