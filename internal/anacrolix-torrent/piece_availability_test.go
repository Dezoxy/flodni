package torrent

import (
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
)

// claimingPeer reports itself as having every piece while its bitmap holds only the pieces it
// claimed, as a connection does before the info trims claims to the piece count.
type claimingPeer struct {
	peerImpl
	claimed *roaring.Bitmap
}

func (p *claimingPeer) peerHasAllPieces() (all, known bool) { return true, true }
func (p *claimingPeer) peerPieces() *roaring.Bitmap         { return p.claimed }

// Availability counted when the info arrives must match what decPeerPieceAvailability takes back,
// which walks the peer's bitmap: counting a piece the peer never claimed leaves it available after
// the peer leaves, and the decrement later panics.
func TestPieceAvailabilityCountsClaimedPiecesOnly(t *testing.T) {
	peer := &claimingPeer{claimed: roaring.BitmapOf(1, 3)}
	tor := &Torrent{webSeeds: map[string]*Peer{"peer": {peerImpl: peer}}}

	for piece, want := range map[pieceIndex]int{0: 0, 1: 1, 2: 0, 3: 1} {
		if got := tor.selectivePieceAvailabilityFromPeers(piece); got != want {
			t.Errorf("piece %d: availability %d, want %d", piece, got, want)
		}
	}
}
