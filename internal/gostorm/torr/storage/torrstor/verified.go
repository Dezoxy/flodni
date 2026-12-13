package torrstor

import (
	"bytes"
	"context"
	"errors"
)

var errVerifiedReadChanged = errors.New("verified read no longer matches completed torrent storage")

// ReadVerifiedContext checks bytes copied by a strict reader. The engine
// releases its lock between looking at piece completion and copying the bytes,
// so the RAM buffer may have been evicted and repopulated in the meantime.
// A mismatch ends this read so its caller can retry the range.
func (r *Reader) ReadVerifiedContext(ctx context.Context, p []byte) (int, error) {
	off := r.Offset()
	n, err := r.ReadContext(ctx, p)
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if n > 0 && (n > len(p) || off < 0 || off > r.file.Length()-int64(n) ||
		!r.cache.matchesCompletedBytes(r.file.Offset()+off, p[:n])) {
		return 0, errVerifiedReadChanged
	}
	r.mu.Lock()
	closed := r.isClosed
	r.mu.Unlock()
	if closed || r.cache.isClosed.Load() {
		return 0, errVerifiedReadChanged
	}
	return n, err
}

func (c *Cache) matchesCompletedBytes(off int64, want []byte) bool {
	if c.pieceLength <= 0 || off < 0 || off > c.totalLength-int64(len(want)) {
		return false
	}
	for len(want) > 0 {
		index, within := int(off/c.pieceLength), off%c.pieceLength
		n := min(int64(len(want)), c.pieceLength-within)
		c.muReaders.RLock()
		piece := c.pieces[index]
		c.muReaders.RUnlock()
		if piece == nil || !piece.matchesCompletedBytes(within, want[:n]) {
			return false
		}
		off += n
		want = want[n:]
	}
	return true
}

func (p *Piece) matchesCompletedBytes(off int64, want []byte) bool {
	mem := p.mPiece
	mem.mu.RLock()
	defer mem.mu.RUnlock()
	end := off + int64(len(want))
	// A hash failure can clear completion independently of the buffer lock.
	return p.Complete.Load() && end <= int64(len(mem.buffer)) &&
		bytes.Equal(mem.buffer[off:end], want) && p.Complete.Load()
}
