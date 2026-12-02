package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
)

// peersAsk is what the engine was asked for a stall's peers.
type peersAsk struct {
	hash string
	idx  int
	off  int64
	n    int
	at   time.Time
}

// stubStallPeers replaces the engine lookup with a fixed answer and records the questions.
func stubStallPeers(t *testing.T, sp torrent.StallPeers, ok bool) *[]peersAsk {
	t.Helper()
	var asks []peersAsk
	prev := stallPeersOf
	stallPeersOf = func(hash string, idx int, off int64, n int, since time.Time) (torrent.StallPeers, bool) {
		asks = append(asks, peersAsk{hash, idx, off, n, since})
		return sp, ok
	}
	t.Cleanup(func() { stallPeersOf = prev })
	return &asks
}

// peerCount is one cell of the peer-evidence counter, unconfirmed row.
func peerCount(origin, verdict, slots int) int64 {
	return keepaliveCounters.stallPeers[0][origin][verdict][slots].Load()
}

// peerTotal is every cell of the peer-evidence counter, both confirmed rows.
func peerTotal() (n int64) {
	for c := range keepaliveCounters.stallPeers {
		for o := range keepaliveCounters.stallPeers[c] {
			for v := range keepaliveCounters.stallPeers[c][o] {
				for s := range keepaliveCounters.stallPeers[c][o][v] {
					n += keepaliveCounters.stallPeers[c][o][v][s].Load()
				}
			}
		}
	}
	return n
}

func TestStallPeerVerdict(t *testing.T) {
	for _, tc := range []struct {
		name string
		sp   torrent.StallPeers
		ok   bool
		want int
	}{
		{"engine could not answer", torrent.StallPeers{HavePiece: 5, Willing: 5}, false, stallVerdictUnknown},
		{"nobody has the piece", torrent.StallPeers{Connected: 8}, true, stallVerdictNone},
		{"all who have it are choking", torrent.StallPeers{Connected: 8, HavePiece: 3, ChokingLong: 2}, true, stallVerdictChoking},
		{"one willing peer", torrent.StallPeers{Connected: 8, HavePiece: 3, Willing: 1}, true, stallVerdictOne},
		{"two willing peers", torrent.StallPeers{Connected: 8, HavePiece: 3, Willing: 2}, true, stallVerdictSeveral},
		{"many willing peers", torrent.StallPeers{Connected: 8, HavePiece: 8, Willing: 8}, true, stallVerdictSeveral},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stallPeerVerdict(tc.sp, tc.ok); got != tc.want {
				t.Errorf("verdict = %s, want %s", stallVerdictNames[got], stallVerdictNames[tc.want])
			}
		})
	}
}

func TestStallSlotsOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		sp   torrent.StallPeers
		ok   bool
		want int
	}{
		{"engine could not answer", torrent.StallPeers{Connected: 50, MaxConns: 50}, false, stallSlotsFree},
		{"connected at the cap", torrent.StallPeers{Connected: 50, MaxConns: 50}, true, stallSlotsFull},
		{"connected over the cap", torrent.StallPeers{Connected: 51, MaxConns: 50}, true, stallSlotsFull},
		{"one below the cap", torrent.StallPeers{Connected: 49, MaxConns: 50}, true, stallSlotsFree},
		{"no cap known", torrent.StallPeers{Connected: 10, MaxConns: 0}, true, stallSlotsFree},
		{"no peers and no cap", torrent.StallPeers{}, true, stallSlotsFree},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stallSlotsOf(tc.sp, tc.ok); got != tc.want {
				t.Errorf("slots = %s, want %s", stallSlotNames[got], stallSlotNames[tc.want])
			}
		})
	}
}

// A stall asks the engine about the read's own span from the second it began, and counts under
// its origin, verdict and slots; the session tallies move with it.
func TestCountStallRecordsPeerEvidence(t *testing.T) {
	const off = 500 * stallMiB
	sess, clock := stallEnv(t)
	sess.fileIndex = 3
	stubRefetched(t, false)
	asks := stubStallPeers(t, torrent.StallPeers{Connected: 50, MaxConns: 50, HavePiece: 4, Willing: 1}, true)

	stallRead(srcFetchBlock, slow, off)

	if got := peerCount(stallOriginNoPump, stallVerdictOne, stallSlotsFull); got != 1 {
		t.Errorf("no_pump/one/full = %d, want 1", got)
	}
	if n := peerTotal(); n != 1 {
		t.Errorf("peer evidence cells sum to %d, want 1", n)
	}
	if len(*asks) != 1 {
		t.Fatalf("engine asked %d times, want 1", len(*asks))
	}
	if a := (*asks)[0]; a.hash != kaHashA || a.idx != 3 || a.off != off || a.n != int(stallMiB) || !a.at.Equal(clock.Add(-slow)) {
		t.Errorf("asked %+v, want hash %s file 3 off %d n %d at %v", a, kaHashA, off, stallMiB, clock.Add(-slow))
	}
	if got := sess.stallByVerdict[stallVerdictOne].Load(); got != 1 {
		t.Errorf("session verdict one = %d, want 1", got)
	}
	if got := sess.stallBySlots[stallSlotsFull].Load(); got != 1 {
		t.Errorf("session slots full = %d, want 1", got)
	}
}

// The peer counts are summed per kind over the stalls the engine answered for, and a stall with
// willing peers and no delivery counts as willing idle; an unanswered stall adds nothing.
func TestCountStallPeerSumsAndWillingIdle(t *testing.T) {
	for _, tc := range []struct {
		name string
		sp   torrent.StallPeers
		ok   bool
		sums [numStallKinds]int64
		idle int64
	}{
		{"willing and nobody delivered", torrent.StallPeers{Connected: 12, MaxConns: 50, HavePiece: 5, Willing: 3, ChokingLong: 1, Delivered: 0}, true,
			[numStallKinds]int64{12, 5, 3, 1, 0}, 1},
		{"willing and one delivered", torrent.StallPeers{Connected: 12, MaxConns: 50, HavePiece: 5, Willing: 3, ChokingLong: 1, Delivered: 1}, true,
			[numStallKinds]int64{12, 5, 3, 1, 1}, 0},
		{"peers have it but none is willing", torrent.StallPeers{Connected: 12, MaxConns: 50, HavePiece: 2, ChokingLong: 2}, true,
			[numStallKinds]int64{12, 2, 0, 2, 0}, 0},
		{"nobody has it", torrent.StallPeers{Connected: 12, MaxConns: 50}, true,
			[numStallKinds]int64{12, 0, 0, 0, 0}, 0},
		{"the engine could not answer", torrent.StallPeers{Connected: 12, HavePiece: 5, Willing: 3}, false,
			[numStallKinds]int64{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess, _ := stallEnv(t)
			sess.fileIndex = 3
			stubRefetched(t, false)
			stubStallPeers(t, tc.sp, tc.ok)
			stallRead(srcFetchBlock, slow, 500*stallMiB)
			for kind, name := range stallKindNames {
				if got := keepaliveCounters.stallPeerSums[0][stallOriginNoPump][kind].Load(); got != tc.sums[kind] {
					t.Errorf("sum %s = %d, want %d", name, got, tc.sums[kind])
				}
				if got := sess.stallPeerSums[kind].Load(); got != tc.sums[kind] {
					t.Errorf("session sum %s = %d, want %d", name, got, tc.sums[kind])
				}
			}
			if got := keepaliveCounters.stallWillingIdle[0][stallOriginNoPump].Load(); got != tc.idle {
				t.Errorf("willing idle = %d, want %d", got, tc.idle)
			}
			if got := sess.stallWillingIdle.Load(); got != tc.idle {
				t.Errorf("session willing idle = %d, want %d", got, tc.idle)
			}
		})
	}
}

// The counter sums to the stalls of flodni_read_stalls_total, whatever the engine answers.
func TestCountStallPeerEvidenceSumsToStalls(t *testing.T) {
	sess, _ := stallEnv(t)
	sess.fileIndex = 3
	stubRefetched(t, false)
	stubStallPeers(t, torrent.StallPeers{Connected: 3, MaxConns: 50}, true)
	stallRead(srcFetchBlock, slow, 500*stallMiB)
	stallRead(srcFetchBlock, slow, 600*stallMiB)
	stallRead(srcFetchBlock, ttffStallDuration, 700*stallMiB) // not a stall
	p, k := stallCounts()
	if n := peerTotal(); n != p+k || n != 2 {
		t.Errorf("peer evidence = %d, stalls = %d, want both 2", n, p+k)
	}
	if got := peerCount(stallOriginNoPump, stallVerdictNone, stallSlotsFree); got != 2 {
		t.Errorf("no_pump/none/free = %d, want 2", got)
	}
}

// Without a hash, a file index or returned bytes the engine is not asked and the verdict is
// unknown (free slots); the stall still counts.
func TestCountStallPeerEvidenceUnknownWithoutAKey(t *testing.T) {
	t.Run("no session", func(t *testing.T) {
		resetKeepaliveState(t)
		stubRefetched(t, false)
		asks := stubStallPeers(t, torrent.StallPeers{HavePiece: 9, Willing: 9}, true)
		ttffRead("/m/none.mkv", srcFetchBlock, slow, int(stallMiB), 0, stallRoleSecond)
		if len(*asks) != 0 {
			t.Errorf("engine asked %d times", len(*asks))
		}
		if got := peerCount(stallOriginNoPump, stallVerdictUnknown, stallSlotsFree); got != 1 {
			t.Errorf("no_pump/unknown/free = %d, want 1", got)
		}
	})
	t.Run("no file index", func(t *testing.T) {
		stallEnv(t) // the stub of this session carries index 0
		stubRefetched(t, false)
		asks := stubStallPeers(t, torrent.StallPeers{HavePiece: 9, Willing: 9}, true)
		stallRead(srcFetchBlock, slow, 500*stallMiB)
		if len(*asks) != 0 {
			t.Errorf("engine asked %d times", len(*asks))
		}
		if got := peerCount(stallOriginNoPump, stallVerdictUnknown, stallSlotsFree); got != 1 {
			t.Errorf("no_pump/unknown/free = %d, want 1", got)
		}
	})
	t.Run("empty read", func(t *testing.T) {
		sess, _ := stallEnv(t)
		sess.fileIndex = 3
		stubRefetched(t, false)
		asks := stubStallPeers(t, torrent.StallPeers{HavePiece: 9, Willing: 9}, true)
		ttffRead("/m/s.mkv", srcFetchBlock, slow, 0, 500*stallMiB, stallRoleSecond)
		if len(*asks) != 0 {
			t.Errorf("engine asked %d times for an empty read", len(*asks))
		}
		if got := sess.stallByVerdict[stallVerdictUnknown].Load(); got != 1 {
			t.Errorf("session verdict unknown = %d, want 1", got)
		}
	})
}

// A read at or under the threshold asks nothing about peers and counts nothing.
func TestStallPeersNotAskedForFastReads(t *testing.T) {
	sess, _ := stallEnv(t)
	sess.fileIndex = 3
	stubRefetched(t, false)
	asks := stubStallPeers(t, torrent.StallPeers{}, true)
	stallRead(srcFetchBlock, ttffStallDuration, 500*stallMiB)
	if len(*asks) != 0 || peerTotal() != 0 {
		t.Errorf("a read at the threshold asked %d times and counted %d", len(*asks), peerTotal())
	}
}

// The real lookup answers not ok for a torrent the engine does not hold.
func TestStallPeersOfDefaultUnknownTorrent(t *testing.T) {
	if _, ok := stallPeersOf(kaHashA, 1, 0, 10, time.Now()); ok {
		t.Error("the default lookup answered for an unknown torrent")
	}
}

// Every combination is present from 0, the HELP defines the labels, and the hedge outcome
// series are there for both winners.
func TestStallPeersMetricSeries(t *testing.T) {
	resetKeepaliveState(t)
	body := scrape(t).Body.String()
	for _, conf := range []string{"true", "false"} {
		for _, origin := range stallOriginNames {
			for _, verdict := range stallVerdictNames {
				for _, slots := range stallSlotNames {
					want := fmt.Sprintf(`flodni_read_stall_peers_total{confirmed=%q,origin=%q,verdict=%q,slots=%q} 0`, conf, origin, verdict, slots)
					if !strings.Contains(body, want+"\n") {
						t.Errorf("series missing: %s", want)
					}
				}
			}
		}
	}
	for _, conf := range []string{"true", "false"} {
		for _, origin := range stallOriginNames {
			for _, kind := range stallKindNames {
				want := fmt.Sprintf(`flodni_read_stall_peer_sum_total{confirmed=%q,origin=%q,kind=%q} 0`, conf, origin, kind)
				if !strings.Contains(body, want+"\n") {
					t.Errorf("series missing: %s", want)
				}
			}
			want := fmt.Sprintf(`flodni_read_stall_willing_idle_total{confirmed=%q,origin=%q} 0`, conf, origin)
			if !strings.Contains(body, want+"\n") {
				t.Errorf("series missing: %s", want)
			}
		}
	}
	for _, winner := range []string{"hedge", "original"} {
		if want := fmt.Sprintf(`flodni_engine_hedge_outcomes_total{winner=%q} `, winner); !strings.Contains(body, want) {
			t.Errorf("series missing: %s", want)
		}
	}
	helps := map[string][]string{
		"flodni_read_stall_peers_total":        append(append([]string{"slow read returns", "window of the read"}, stallVerdictNames[:]...), stallSlotNames[:]...),
		"flodni_read_stall_peer_sum_total":     append([]string{"verdict!=\"unknown\"", "mean per stall"}, stallKindNames[:]...),
		"flodni_read_stall_willing_idle_total": {"willing", "none of the peers"},
		"flodni_engine_hedge_outcomes_total":   {"hedge", "original", "neither", "cancelled"},
	}
	found := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		for fam, words := range helps {
			if !strings.HasPrefix(line, "# HELP "+fam+" ") {
				continue
			}
			found[fam] = true
			for _, w := range words {
				if !strings.Contains(line, w) {
					t.Errorf("HELP of %s lacks %q: %s", fam, w, line)
				}
			}
		}
	}
	for fam := range helps {
		if !found[fam] {
			t.Errorf("no HELP line for %s", fam)
		}
	}
}

// The [Play] line carries the peer verdicts and the slot tally, merged over resumed sessions
// like the origin counts.
func TestPlayRecordCountsStallPeerEvidence(t *testing.T) {
	lines, advance := playEnv(t, true)
	stubRefetched(t, false)
	answers := []torrent.StallPeers{
		{Connected: 50, MaxConns: 50},                                         // none, full
		{Connected: 10, MaxConns: 50, HavePiece: 2, ChokingLong: 2},           // choking, free
		{Connected: 10, MaxConns: 50, HavePiece: 2, Willing: 1},               // one, free, willing idle
		{Connected: 50, MaxConns: 50, HavePiece: 5, Willing: 4, Delivered: 1}, // several, full
	}
	next := 0
	prev := stallPeersOf
	stallPeersOf = func(string, int, int64, int, time.Time) (torrent.StallPeers, bool) {
		a := answers[next]
		next++
		return a, true
	}
	t.Cleanup(func() { stallPeersOf = prev })

	s1 := playStarted(t)
	s1.confirmed.Store(true)
	s1.fileIndex = 3
	advance(time.Second)
	ttffRead(playPath, srcFetchBlock, 2*time.Second, 2<<20, 0, stallRolePrimary)
	ttffRead(playPath, srcFetchBlock, 2*time.Second, 2<<20, 1<<20, stallRolePrimary)
	globalOpenTracker.Inc(rHash, playPath) // a pause: the player still holds the handle
	t.Cleanup(func() { globalOpenTracker.Dec(rHash, playPath) })
	s1.closeSession()

	advance(5 * time.Minute)
	ttffRead(playPath, srcFetchBlock, 2*time.Second, 2<<20, 0, stallRolePrimary) // resumes
	ttffRead(playPath, srcFetchBlock, 2*time.Second, 2<<20, 1<<20, stallRolePrimary)
	// A fifth stall for the session that has no file index to ask about: unknown.
	v, ok := sessions.Load(playPath)
	if !ok {
		t.Fatal("no resumed session")
	}
	v.(*TTFFSession).fileIndex = 0
	ttffRead(playPath, srcFetchBlock, 2*time.Second, 2<<20, 2<<20, stallRolePrimary)
	globalOpenTracker.Dec(rHash, playPath)
	v.(*TTFFSession).closeSession()
	globalOpenTracker.Inc(rHash, playPath)

	got := lines()
	if len(got) != 1 {
		t.Fatalf("[Play] lines = %d, want 1: %v", len(got), got)
	}
	f := playFields(t, got[0])
	wantField(t, f, "stalls", "5")
	wantField(t, f, "stalls_peers_none", "1")
	wantField(t, f, "stalls_peers_choking", "1")
	wantField(t, f, "stalls_peers_one", "1")
	wantField(t, f, "stalls_peers_several", "1")
	wantField(t, f, "stalls_peers_unknown", "1")
	wantField(t, f, "stalls_slots_full", "2")
	wantField(t, f, "stalls_willing_idle", "1")
	wantField(t, f, "stall_peers_connected", "120") // the unknown stall adds nothing
	wantField(t, f, "stall_peers_have", "9")
	wantField(t, f, "stall_peers_willing", "5")
	wantField(t, f, "stall_peers_choking_long", "2")
	wantField(t, f, "stall_peers_delivered", "1")
}
