package torrstor

import "github.com/anacrolix/torrent"

// ReadVerifiedResident copies bytes from completed RAM pieces without creating a
// reader or changing access records. It leaves dst unchanged if any piece misses.
// The limit matches the subtitle planner's maximum metadata budget.
func (c *Cache) ReadVerifiedResident(live *torrent.Torrent, offset int64, dst []byte) bool {
	if live == nil || c.isClosed.Load() || c.pieceLength <= 0 || len(dst) == 0 ||
		len(dst) > 1<<20 || offset < 0 || offset > c.totalLength-int64(len(dst)) {
		return false
	}

	var inline [256]byte
	buf := inline[:]
	if len(dst) > len(buf) {
		buf = make([]byte, len(dst))
	}
	buf = buf[:len(dst)]
	for pending := buf; len(pending) > 0; {
		index, within := int(offset/c.pieceLength), offset%c.pieceLength
		n := min(int64(len(pending)), c.pieceLength-within)
		c.muReaders.RLock()
		piece, bound := c.pieces[index], c.torrent == live
		c.muReaders.RUnlock()
		if !bound || piece == nil || !piece.copyCompletedBytes(within, pending[:n]) {
			return false
		}
		offset += n
		pending = pending[n:]
	}
	if c.isClosed.Load() {
		return false
	}
	copy(dst, buf)
	return true
}

func (p *Piece) copyCompletedBytes(off int64, dst []byte) bool {
	mem := p.mPiece
	mem.mu.RLock()
	defer mem.mu.RUnlock()
	end := off + int64(len(dst))
	// MarkNotComplete can clear completion independently of the buffer lock.
	if !p.Complete.Load() || mem.writes != mem.verifiedWrites || end > int64(len(mem.buffer)) {
		return false
	}
	copy(dst, mem.buffer[off:end])
	return p.Complete.Load()
}
