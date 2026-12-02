package daemon

import (
	"time"

	"github.com/anacrolix/torrent"

	"flodni/internal/gostorm/torr"
)

// The engine side of the stall origin. It lives apart from confirmed_counters.go, which the
// keep-alive hold predicate shares and which must not import the engine.

// stallRefetched asks the engine whether a piece covering [off, off+n) of file fileIdx of the
// torrent completed again at or after since. A var so tests can answer without a torrent.
var stallRefetched = func(hash string, fileIdx int, off int64, n int, since time.Time) bool {
	return torr.PeekTorrent(hash).RefetchedRangeSince(fileIdx, off, int64(n), since)
}

// stallOriginOf classifies a stall. The engine is asked only when the session gives a hash
// and a file index and the read returned bytes; a stall is rare, so the lookup (one snapshot of
// the torrent's cache under its reader read lock) is not on the path of a read that is fast.
func stallOriginOf(path, hash string, fileIdx int, off int64, n int, d time.Duration) int {
	if hash != "" && fileIdx > 0 && n > 0 && stallRefetched(hash, fileIdx, off, n, ttffNow().Add(-d)) {
		return stallOriginEvicted
	}
	ps := pumpStateFor(path)
	if ps == nil {
		return stallOriginNoPump
	}
	if ps.pumpOff.Load() <= off {
		return stallOriginPumpBehind
	}
	return stallOriginSwarm
}

// stallPeersOf asks the engine what its connected peers looked like for the first piece of
// [off, off+n) of file fileIdx over the window that began at since. ok is false when the engine
// cannot answer. A var so tests can answer without a torrent.
var stallPeersOf = func(hash string, fileIdx int, off int64, n int, since time.Time) (torrent.StallPeers, bool) {
	return torr.PeekTorrent(hash).StallPeersForRange(fileIdx, off, int64(n), since)
}

// stallPeerEvidence is what the engine's peers looked like for a stall: the verdict and slots
// labels, whether the engine answered at all, and the counts behind the labels. The counts are
// zero when ok is false.
type stallPeerEvidence struct {
	verdict, slots int
	ok             bool
	connected      int
	havePiece      int
	willing        int
	chokingLong    int
	delivered      int
}

// willingIdle: willing peers had the piece and none of the peers that had it sent anything useful
// during the stall.
func (e stallPeerEvidence) willingIdle() bool {
	return e.ok && e.willing >= 1 && e.delivered == 0
}

// stallPeerEvidenceOf asks what the engine's peers looked like for a stall. The engine is asked
// under the same condition as the refetch check and, like it, when the slow read has returned;
// the window is the read's own, from ttffNow minus d. It only observes: a stall is rare and the
// answer changes nothing the engine does.
func stallPeerEvidenceOf(hash string, fileIdx int, off int64, n int, d time.Duration) stallPeerEvidence {
	var sp torrent.StallPeers
	ok := false
	if hash != "" && fileIdx > 0 && n > 0 {
		sp, ok = stallPeersOf(hash, fileIdx, off, n, ttffNow().Add(-d))
	}
	ev := stallPeerEvidence{verdict: stallPeerVerdict(sp, ok), slots: stallSlotsOf(sp, ok), ok: ok}
	if ok {
		ev.connected, ev.havePiece, ev.willing = sp.Connected, sp.HavePiece, sp.Willing
		ev.chokingLong, ev.delivered = sp.ChokingLong, sp.Delivered
	}
	return ev
}

// stallPeerVerdict classifies the peers of a stall, in this order: unknown when the engine could
// not answer, none when no connected peer had the piece, choking when some had it and none was
// willing, one or several by the number of willing peers.
func stallPeerVerdict(sp torrent.StallPeers, ok bool) int {
	switch {
	case !ok:
		return stallVerdictUnknown
	case sp.HavePiece == 0:
		return stallVerdictNone
	case sp.Willing == 0:
		return stallVerdictChoking
	case sp.Willing == 1:
		return stallVerdictOne
	default:
		return stallVerdictSeveral
	}
}

// stallSlotsOf is full when the engine reported a connection cap and the torrent was at or over
// it, free otherwise (a cap of 0 and an unanswered question included).
func stallSlotsOf(sp torrent.StallPeers, ok bool) int {
	if ok && sp.MaxConns > 0 && sp.Connected >= sp.MaxConns {
		return stallSlotsFull
	}
	return stallSlotsFree
}
