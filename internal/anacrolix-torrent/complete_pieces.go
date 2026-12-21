package torrent

// CompletePieces reports, for pieces [first, first+n), whether each is verified complete.
// Pieces outside the torrent read as false. It takes the client read lock once, the lock
// PieceState takes, and does only bitmap lookups under it, so a caller can scan a long run
// without holding the lock for more than a few microseconds.
func (t *Torrent) CompletePieces(first, n int) []bool {
	if n <= 0 {
		return nil
	}
	t.cl.rLock()
	defer t.cl.rUnlock()
	out := make([]bool, n)
	if !t.haveInfo() {
		return out
	}
	total := t.numPieces()
	for k := range out {
		if i := first + k; i >= 0 && i < total {
			out[k] = t.pieceComplete(i)
		}
	}
	return out
}

// TryCompletePieces samples the pieces covering torrent bytes [from, limit).
// Return nil for a closed torrent, an invalid or oversized range, or a busy
// lock. Never wait behind a writer on the demand read path.
func (t *Torrent) TryCompletePieces(from, limit int64, maxPieces int) (pieceLen int64, first int, complete []bool) {
	if from < 0 || limit <= from || maxPieces <= 0 || !t.cl._mu.internal.TryRLock() {
		return
	}
	defer t.cl.rUnlock()
	if t.closed.IsSet() || !t.nameMu.TryRLock() {
		return
	}
	defer t.nameMu.RUnlock()
	if !t.haveInfo() || t.info.PieceLength <= 0 {
		return
	}
	pl := t.info.PieceLength
	start, last := from/pl, (limit-1)/pl
	if last >= int64(t.numPieces()) || last-start >= int64(maxPieces) {
		return
	}
	complete = make([]bool, last-start+1)
	for i := range complete {
		complete[i] = t.pieceComplete(int(start) + i)
	}
	return pl, int(start), complete
}
