package torrent

import (
	"testing"
	"time"
)

func TestTallyStallPeers(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	since := now.Add(-10 * time.Second)
	long := now.Add(-stallChokingLongAfter)
	for _, tc := range []struct {
		name  string
		facts []stallPeerFact
		want  StallPeers
	}{
		{
			name: "willing throughout",
			facts: []stallPeerFact{
				{hasPiece: true, chokeStateSince: since.Add(-time.Minute)},
			},
			want: StallPeers{Connected: 1, MaxConns: 50, HavePiece: 1, Willing: 1},
		},
		{
			name: "unchoked at since is still willing",
			facts: []stallPeerFact{
				{hasPiece: true, chokeStateSince: since},
			},
			want: StallPeers{Connected: 1, MaxConns: 50, HavePiece: 1, Willing: 1},
		},
		{
			name: "unchoked after since is not willing",
			facts: []stallPeerFact{
				{hasPiece: true, chokeStateSince: since.Add(time.Nanosecond)},
			},
			want: StallPeers{Connected: 1, MaxConns: 50, HavePiece: 1},
		},
		{
			name: "choking for under 30 s is not long",
			facts: []stallPeerFact{
				{hasPiece: true, choking: true, chokeStateSince: long.Add(time.Nanosecond)},
			},
			want: StallPeers{Connected: 1, MaxConns: 50, HavePiece: 1},
		},
		{
			name: "choking for exactly 30 s is long",
			facts: []stallPeerFact{
				{hasPiece: true, choking: true, chokeStateSince: long},
			},
			want: StallPeers{Connected: 1, MaxConns: 50, HavePiece: 1, ChokingLong: 1},
		},
		{
			name: "choking for over 30 s is long and never willing",
			facts: []stallPeerFact{
				{hasPiece: true, choking: true, chokeStateSince: since.Add(-time.Hour)},
			},
			want: StallPeers{Connected: 1, MaxConns: 50, HavePiece: 1, ChokingLong: 1},
		},
		{
			name: "delivered in the window",
			facts: []stallPeerFact{
				{hasPiece: true, chokeStateSince: since.Add(-time.Minute), lastUseful: since},
				{hasPiece: true, chokeStateSince: since.Add(-time.Minute), lastUseful: now},
			},
			want: StallPeers{Connected: 2, MaxConns: 50, HavePiece: 2, Willing: 2, Delivered: 2},
		},
		{
			name: "delivered before the window or never",
			facts: []stallPeerFact{
				{hasPiece: true, chokeStateSince: since.Add(-time.Minute), lastUseful: since.Add(-time.Nanosecond)},
				{hasPiece: true, chokeStateSince: since.Add(-time.Minute)},
			},
			want: StallPeers{Connected: 2, MaxConns: 50, HavePiece: 2, Willing: 2},
		},
		{
			name: "peers without the piece count only as connected",
			facts: []stallPeerFact{
				{chokeStateSince: since.Add(-time.Minute), lastUseful: now},
				{choking: true, chokeStateSince: since.Add(-time.Hour), lastUseful: now},
				{hasPiece: true, chokeStateSince: since.Add(-time.Minute)},
			},
			want: StallPeers{Connected: 3, MaxConns: 50, HavePiece: 1, Willing: 1},
		},
		{
			name:  "no peers",
			facts: nil,
			want:  StallPeers{MaxConns: 50},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tallyStallPeers(tc.facts, since, now, 50); got != tc.want {
				t.Errorf("tally = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A peer that never changed its choke state has been in its current state since the handshake.
func TestChokeStateStart(t *testing.T) {
	handshake := time.Unix(1_700_000_000, 0)
	changed := handshake.Add(time.Minute)
	if got := chokeStateStart(time.Time{}, handshake); !got.Equal(handshake) {
		t.Errorf("no transition: %v, want the handshake %v", got, handshake)
	}
	if got := chokeStateStart(changed, handshake); !got.Equal(changed) {
		t.Errorf("a transition: %v, want %v", got, changed)
	}
}

// Only a real transition moves peerChokeChangedAt: a Choke while already choking (the state
// every connection starts in) and an Unchoke while already unchoked change nothing.
func TestSetPeerChokingRecordsRealTransitionsOnly(t *testing.T) {
	c := &PeerConn{Peer: Peer{peerChoking: true}}

	c.setPeerChoking(true)
	if !c.peerChokeChangedAt.IsZero() {
		t.Fatal("a Choke on a connection that starts choked set the time")
	}

	c.setPeerChoking(false)
	unchokedAt := c.peerChokeChangedAt
	if c.peerChoking || unchokedAt.IsZero() {
		t.Fatalf("Unchoke: choking=%v at=%v", c.peerChoking, unchokedAt)
	}
	c.setPeerChoking(false)
	if !c.peerChokeChangedAt.Equal(unchokedAt) {
		t.Fatal("a repeated Unchoke moved the time")
	}

	longAgo := time.Unix(1_000_000_000, 0)
	c.peerChokeChangedAt = longAgo // so a real transition shows even on a coarse clock
	c.setPeerChoking(true)
	chokedAt := c.peerChokeChangedAt
	if !c.peerChoking || !chokedAt.After(longAgo) {
		t.Fatalf("Choke: choking=%v at=%v, want a time after %v", c.peerChoking, chokedAt, longAgo)
	}
	c.setPeerChoking(true)
	if !c.peerChokeChangedAt.Equal(chokedAt) {
		t.Fatal("a repeated Choke moved the time")
	}
}

func TestHedgeOutcomeOf(t *testing.T) {
	owner, other := &Peer{}, &Peer{}
	for _, tc := range []struct {
		name     string
		hedged   bool
		owner    *Peer
		receiver *Peer
		stale    bool
		want     hedgeOutcome
	}{
		{"not hedged", false, nil, owner, false, hedgeNone},
		{"not hedged, owner known", false, owner, owner, false, hedgeNone},
		{"hedged and the owner delivered", true, owner, owner, false, hedgeOriginalFirst},
		{"hedged and another peer delivered", true, owner, other, false, hedgeHedgeFirst},
		{"hedged and the request has no owner left", true, nil, other, false, hedgeHedgeFirst},
		{"hedged and a peer whose request was cancelled answered late", true, owner, other, true, hedgeNone},
		{"stale flag does not hide the owner", true, owner, owner, true, hedgeOriginalFirst},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hedgeOutcomeOf(tc.hedged, tc.owner, tc.receiver, tc.stale); got != tc.want {
				t.Errorf("outcome = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNoteHedgeOutcomeCounts(t *testing.T) {
	before := ProcessCounters()
	noteHedgeOutcome(hedgeNone)
	noteHedgeOutcome(hedgeHedgeFirst)
	noteHedgeOutcome(hedgeHedgeFirst)
	noteHedgeOutcome(hedgeOriginalFirst)
	after := ProcessCounters()
	if d := after.HedgeWonByHedge - before.HedgeWonByHedge; d != 2 {
		t.Errorf("hedge wins = %d, want 2", d)
	}
	if d := after.HedgeWonByOriginal - before.HedgeWonByOriginal; d != 1 {
		t.Errorf("original wins = %d, want 1", d)
	}
}

// StallPeers reads real PeerConns under the client lock: three peers, one willing for piece 1,
// one choking it for a minute and one that does not have it.
func TestStallPeersReadsConnections(t *testing.T) {
	tor := newForgetTorrent(t) // 4 pieces
	now := time.Now()
	since := now.Add(-10 * time.Second)
	mk := func(pieces ...int) *PeerConn {
		c := &PeerConn{Peer: Peer{t: tor, completedHandshake: now.Add(-time.Hour)}}
		c.peerImpl = c
		for _, p := range pieces {
			c._peerPieces.AddInt(p)
		}
		return c
	}
	willing := mk(1)
	willing.lastUsefulChunkReceived = now.Add(-time.Second)
	choking := mk(1, 2)
	choking.peerChoking = true
	choking.peerChokeChangedAt = now.Add(-time.Minute)
	without := mk(3)
	tor.cl.lock()
	for _, c := range []*PeerConn{willing, choking, without} {
		tor.conns[c] = struct{}{}
	}
	tor.cl.unlock()
	t.Cleanup(func() {
		tor.cl.lock()
		clear(tor.conns)
		tor.cl.unlock()
	})

	maxConns := tor.maxEstablishedConns
	got := tor.StallPeers(1, since)
	want := StallPeers{Connected: 3, MaxConns: maxConns, HavePiece: 2, Willing: 1, ChokingLong: 1, Delivered: 1}
	if got != want {
		t.Errorf("piece 1: %+v, want %+v", got, want)
	}
	// Out of range pieces keep only the connection facts.
	for _, piece := range []int{-1, 4, 100} {
		got = tor.StallPeers(piece, since)
		want = StallPeers{Connected: 3, MaxConns: maxConns}
		if got != want {
			t.Errorf("piece %d: %+v, want %+v", piece, got, want)
		}
	}
}

// With no info yet there is no piece to ask about: only the connection facts are reported.
func TestStallPeersWithoutInfo(t *testing.T) {
	tor := newForgetTorrent(t)
	tor.cl.lock()
	info := tor.info
	tor.info = nil
	tor.cl.unlock()
	t.Cleanup(func() { tor.cl.lock(); tor.info = info; tor.cl.unlock() })
	got := tor.StallPeers(0, time.Now())
	if got != (StallPeers{MaxConns: tor.maxEstablishedConns}) {
		t.Errorf("no info: %+v", got)
	}
}
