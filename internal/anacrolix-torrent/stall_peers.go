package torrent

import "time"

// Flodni addition, observation only: what the swarm looked like for one piece over a stall
// window, and which copy of a hedged request arrived first. Nothing here is read by a decision
// of the engine (which peer is asked, when, how many requests, chokes, hedges, steals, ejects).

// stallChokingLongAfter is how long a peer must have been choking us, at the end of the window,
// to count as ChokingLong.
const stallChokingLongAfter = 30 * time.Second

// StallPeers describes the connected peers for one piece over a stall
// window [since, now]. Observation only.
type StallPeers struct {
	Connected   int // established PeerConns; webseeds are not counted
	MaxConns    int // t.maxEstablishedConns
	HavePiece   int // connected peers that have the piece
	Willing     int // have it, not choking us now, state started at or before since
	ChokingLong int // have it, choking us now, state started 30 s or more before now
	Delivered   int // have it, lastUsefulChunkReceived at or after since
}

// stallPeerFact is what the tally needs to know of one connected peer, copied under the client
// lock so the tally runs without it.
type stallPeerFact struct {
	hasPiece        bool
	choking         bool      // the peer is choking us now
	chokeStateSince time.Time // when that state began (see chokeStateStart)
	lastUseful      time.Time // lastUsefulChunkReceived
}

// chokeStateStart is when the peer's current choke state began: the last real transition, or,
// when it never changed (the zero time), the handshake, from which the state held.
func chokeStateStart(changedAt, handshake time.Time) time.Time {
	if changedAt.IsZero() {
		return handshake
	}
	return changedAt
}

// tallyStallPeers counts the facts over the window [since, now]. Pure.
func tallyStallPeers(facts []stallPeerFact, since, now time.Time, maxConns int) StallPeers {
	out := StallPeers{Connected: len(facts), MaxConns: maxConns}
	for _, f := range facts {
		if !f.hasPiece {
			continue
		}
		out.HavePiece++
		if !f.choking && !f.chokeStateSince.After(since) {
			out.Willing++
		}
		if f.choking && now.Sub(f.chokeStateSince) >= stallChokingLongAfter {
			out.ChokingLong++
		}
		if !f.lastUseful.IsZero() && !f.lastUseful.Before(since) {
			out.Delivered++
		}
	}
	return out
}

// StallPeers describes the connected peers for piece over the window that began at since. It
// takes the client read lock only to copy one small fact per peer. A piece outside the torrent,
// or a torrent with no info yet, reports only Connected and MaxConns.
func (t *Torrent) StallPeers(piece int, since time.Time) StallPeers {
	t.cl.rLock()
	facts := make([]stallPeerFact, 0, len(t.conns))
	valid := t.haveInfo() && piece >= 0 && piece < t.numPieces()
	for c := range t.conns {
		facts = append(facts, stallPeerFact{
			hasPiece:        valid && c.peerHasPiece(piece),
			choking:         c.peerChoking,
			chokeStateSince: chokeStateStart(c.peerChokeChangedAt, c.completedHandshake),
			lastUseful:      c.lastUsefulChunkReceived,
		})
	}
	maxConns := t.maxEstablishedConns
	t.cl.rUnlock()
	return tallyStallPeers(facts, since, time.Now(), maxConns)
}

// setPeerChoking records the peer's choke state and, on a real transition only, when it
// happened. A Choke while already choking (every connection starts choked) or an Unchoke while
// already unchoked changes nothing, so the zero time means no transition since connect. Client
// lock held, like the message loop that calls it.
func (c *Peer) setPeerChoking(choking bool) {
	if c.peerChoking == choking {
		return
	}
	c.peerChoking = choking
	c.peerChokeChangedAt = time.Now()
}

// hedgeOutcome says which copy of a hedged request was first useful.
type hedgeOutcome int

const (
	hedgeNone          hedgeOutcome = iota // not a hedged request: nothing to count
	hedgeOriginalFirst                     // the peer that held the request delivered first
	hedgeHedgeFirst                        // the hedge peer delivered first
)

// hedgeOutcomeOf decides who won. owner is the peer t.requestState held the request for when the
// chunk arrived, read before the request was deleted (nil if none); receiver is the peer the
// chunk came from; staleCopy is true when the receiver had been told to cancel the request (an
// earlier steal), so its chunk is a late copy that is neither the original nor the hedge. Pure,
// so it needs no torrent.
func hedgeOutcomeOf(hedged bool, owner, receiver *Peer, staleCopy bool) hedgeOutcome {
	switch {
	case !hedged:
		return hedgeNone
	case owner == receiver:
		return hedgeOriginalFirst
	case staleCopy:
		return hedgeNone
	default:
		return hedgeHedgeFirst
	}
}

// noteHedgeOutcome counts a useful chunk of a hedged request in the process counters.
func noteHedgeOutcome(o hedgeOutcome) {
	switch o {
	case hedgeOriginalFirst:
		processCounters.hedgeWonByOriginal.Add(1)
	case hedgeHedgeFirst:
		processCounters.hedgeWonByHedge.Add(1)
	}
}
