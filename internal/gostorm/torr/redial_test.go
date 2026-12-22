package torr

import (
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// Privacy pins for the dropped-peer redial (redial_dropped_peer, hard rule 3): a private
// torrent gets back only an address its own tracker gave it, and nothing in the redial
// touches the DHT, PEX or a public tracker.

type fakeRedial struct {
	hash                      metainfo.Hash
	private                   bool
	active, pending, halfOpen int
	missing                   int64
	closed                    chan struct{}
	onMissing                 func()

	mu     sync.Mutex
	added  []torrent.PeerRemoteAddr
	refuse bool // AddPeer takes nothing, as for an address the torrent already knows
}

func newFakeRedial() *fakeRedial {
	return &fakeRedial{hash: metainfo.HashBytes([]byte("redial")), private: true, missing: 1, closed: make(chan struct{})}
}

func (f *fakeRedial) Hash() metainfo.Hash { return f.hash }
func (f *fakeRedial) Private() bool       { return f.private }
func (f *fakeRedial) Peers() (active, pending, halfOpen int) {
	return f.active, f.pending, f.halfOpen
}
func (f *fakeRedial) BytesMissing() int64 {
	if f.onMissing != nil {
		f.onMissing()
	}
	return f.missing
}
func (f *fakeRedial) Closed() <-chan struct{} { return f.closed }
func (f *fakeRedial) AddPeer(a torrent.PeerRemoteAddr) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.added = append(f.added, a)
	if f.refuse {
		return 0
	}
	return 1
}
func (f *fakeRedial) adds() []torrent.PeerRemoteAddr {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]torrent.PeerRemoteAddr(nil), f.added...)
}

func redialEnv(t *testing.T, on bool) {
	t.Helper()
	prevF, prevP, prevD := RedialDroppedPeer, RedialPlaybackWaiting, redialDelay
	RedialDroppedPeer = func() bool { return on }
	RedialPlaybackWaiting = nil
	redialDelay = time.Millisecond
	redialClaims.Clear()
	t.Cleanup(func() {
		RedialDroppedPeer, RedialPlaybackWaiting, redialDelay = prevF, prevP, prevD
	})
}

var testAddr = &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 51413}

// settle waits for the redials in flight to end.
func settle() { redialWG.Wait() }

func TestRedialOnlyFromTheTorrentsOwnTracker(t *testing.T) {
	cases := []struct {
		name string
		src  torrent.PeerSource
		want bool
	}{
		{"own tracker", torrent.PeerSourceTracker, true},
		{"DHT search", torrent.PeerSourceDhtGetPeers, false},
		{"DHT announce", torrent.PeerSourceDhtAnnouncePeer, false},
		{"PEX", torrent.PeerSourcePex, false},
		{"incoming", torrent.PeerSourceIncoming, false},
		{"hole punch", torrent.PeerSourceUtHolepunch, false},
		{"direct add", torrent.PeerSourceDirect, false},
		{"unknown", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			redialEnv(t, true)
			f := newFakeRedial()
			maybeRedial(c.src, f, testAddr)
			settle()
			if got := len(f.adds()) == 1; got != c.want {
				t.Fatalf("redialed = %v, want %v (adds %v)", got, c.want, f.adds())
			}
		})
	}
}

func TestRedialAddsTheDroppedAddressBackOnce(t *testing.T) {
	redialEnv(t, true)
	f := newFakeRedial()
	before := RedialCount()
	maybeRedial(torrent.PeerSourceTracker, f, testAddr)
	settle()
	if a := f.adds(); len(a) != 1 || a[0] != torrent.PeerRemoteAddr(testAddr) {
		t.Fatalf("adds = %v, want exactly the dropped address", a)
	}
	// The same seeder dropping again at once is not redialed in a loop.
	maybeRedial(torrent.PeerSourceTracker, f, testAddr)
	settle()
	if n := len(f.adds()); n != 1 {
		t.Fatalf("adds = %d after a second drop within the gap, want 1", n)
	}
	if RedialCount()-before != 1 {
		t.Fatalf("redial count +%d, want 1", RedialCount()-before)
	}
}

func TestRedialSkipsWhatItShouldNotTouch(t *testing.T) {
	cases := []struct {
		name  string
		on    bool
		setup func(f *fakeRedial)
	}{
		{"switch off", false, func(*fakeRedial) {}},
		{"public torrent", true, func(f *fakeRedial) { f.private = false }},
		{"other peers connected", true, func(f *fakeRedial) { f.active = 2 }},
		{"nothing missing", true, func(f *fakeRedial) { f.missing = 0 }},
		{"torrent closed in the delay", true, func(f *fakeRedial) { close(f.closed) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			redialEnv(t, c.on)
			f := newFakeRedial()
			c.setup(f)
			maybeRedial(torrent.PeerSourceTracker, f, testAddr)
			settle()
			if a := f.adds(); len(a) != 0 {
				t.Fatalf("redialed %v", a)
			}
		})
	}
}

// With the switch unset (the default of a process that never sets the hook) nothing runs.
func TestRedialIsOffWithoutTheHook(t *testing.T) {
	redialEnv(t, true)
	RedialDroppedPeer = nil
	f := newFakeRedial()
	maybeRedial(torrent.PeerSourceTracker, f, testAddr)
	settle()
	if a := f.adds(); len(a) != 0 {
		t.Fatalf("redialed %v with no hook", a)
	}
}

// The adapter against a real engine torrent: private only once the metadata says so, no
// connected peer, and AddPeer queues the address as a tracker peer without dialing here.
func TestRedialAdapterReadsTheEngineTorrent(t *testing.T) {
	cfg := torrent.NewDefaultClientConfig()
	cfg.DataDir = t.TempDir()
	cfg.ListenPort = 0
	cfg.NoDHT = true
	cfg.DisableTrackers = true
	cfg.DisableTCP, cfg.DisableUTP = true, true
	cfg.NoDefaultPortForwarding = true
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })

	yes, no := true, false
	for _, c := range []struct {
		name    string
		private *bool
		want    bool
	}{{"private", &yes, true}, {"public", &no, false}, {"no flag", nil, false}} {
		b, err := bencode.Marshal(metainfo.Info{
			Name: "fixture", Length: 1, PieceLength: 1, Pieces: make([]byte, 20), Private: c.private,
		})
		if err != nil {
			t.Fatal(err)
		}
		tor, fresh := cl.AddTorrentInfoHash(metainfo.HashBytes(b))
		e := engineTorrent{tor}
		if !fresh || e.Private() {
			t.Fatal("unknown metadata considered private")
		}
		if err := tor.SetInfoBytes(b); err != nil {
			t.Fatal(err)
		}
		<-tor.GotInfo()
		if e.Private() != c.want {
			t.Errorf("%s: Private() = %v, want %v", c.name, e.Private(), c.want)
		}
		if e.BytesMissing() <= 0 || e.Hash() != tor.InfoHash() {
			t.Errorf("%s: wrong missing bytes or hash", c.name)
		}
		e.AddPeer(testAddr)
		if active, pending, halfOpen := e.Peers(); active != 0 || pending != 1 || halfOpen != 0 {
			t.Errorf("%s: got %d active, %d pending, %d half open", c.name, active, pending, halfOpen)
		}
	}
}

// A redial the torrent did not take is neither counted nor logged.
func TestRedialCountsOnlyWhatTheTorrentTook(t *testing.T) {
	redialEnv(t, true)
	f := newFakeRedial()
	f.refuse = true
	before := RedialCount()
	maybeRedial(torrent.PeerSourceTracker, f, testAddr)
	settle()
	if RedialCount() != before {
		t.Fatalf("counted a redial the torrent refused")
	}
}

func TestRedialRechecksSwitchBeforeAdding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redialEnv(t, true)
		f := newFakeRedial()
		var disabled atomic.Bool
		RedialDroppedPeer = func() bool { return !disabled.Load() }
		maybeRedial(torrent.PeerSourceTracker, f, testAddr)
		disabled.Store(true)
		advanceRedial(redialDelay)
		if len(f.adds()) != 0 {
			t.Fatal("submitted after switch was disabled")
		}
	})
}

// Advance the virtual clock only after any newly admitted work is parked.
func advanceRedial(d time.Duration) {
	synctest.Wait()
	time.Sleep(d)
	synctest.Wait()
}

func TestRedialPlaybackWaitsForLateDemandAndReusesOneAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redialEnv(t, true)
		redialDelay = 3 * time.Second
		f := newFakeRedial()
		other := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 8), Port: 51413}
		before := RedialCount()
		var waiting atomic.Bool
		var probes atomic.Int32
		RedialPlaybackWaiting = func(hash string) bool {
			probes.Add(1)
			return waiting.Load() && hash == f.hash.HexString()
		}
		maybeRedial(torrent.PeerSourceTracker, f, testAddr)
		for range 100 {
			maybeRedial(torrent.PeerSourceTracker, f, other)
		}
		if redialActive.Load() != 1 {
			t.Fatal("duplicate callbacks scheduled multiple workers")
		}
		advanceRedial(3*time.Second - time.Nanosecond)
		if len(f.adds()) != 0 {
			t.Fatal("early first attempt")
		}
		advanceRedial(time.Nanosecond)
		if len(f.adds()) != 1 || RedialCount()-before != 1 {
			t.Fatal("missing initial attempt")
		}
		advanceRedial(2500*time.Millisecond - time.Nanosecond)
		if probes.Load() != 0 || len(f.adds()) != 1 {
			t.Fatal("queried demand or retried early")
		}
		waiting.Store(true)
		advanceRedial(time.Nanosecond)
		maybeRedial(torrent.PeerSourceTracker, f, other)
		advanceRedial(10 * time.Second)
		added := f.adds()
		if len(added) != 2 || added[0] != testAddr || added[1] != testAddr || probes.Load() != 2 || RedialCount()-before != 2 || redialActive.Load() != 0 {
			t.Fatal("expected precisely two accepted submissions of the original address")
		}
	})
}

func TestRedialPlaybackRechecksEligibility(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe func(*fakeRedial) bool
	}{
		{"closed", func(f *fakeRedial) bool { close(f.closed); return true }},
		{"public or unknown", func(f *fakeRedial) bool { f.private = false; return true }},
		{"active", func(f *fakeRedial) bool { f.active = 1; return true }},
		{"dialing", func(f *fakeRedial) bool { f.halfOpen = 1; return true }},
		{"queued", func(f *fakeRedial) bool { f.pending = 1; return true }},
		{"complete", func(f *fakeRedial) bool { f.missing = 0; return true }},
		{"disabled", func(*fakeRedial) bool { RedialDroppedPeer = func() bool { return false }; return true }},
		{"no wait", func(*fakeRedial) bool { return false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				redialEnv(t, true)
				f := newFakeRedial()
				// Change state inside the probe, immediately before the final
				// eligibility checks, on the worker's own goroutine.
				RedialPlaybackWaiting = func(string) bool { return tc.probe(f) }
				maybeRedial(torrent.PeerSourceTracker, f, testAddr)
				advanceRedial(3 * time.Second)
				if len(f.adds()) != 1 || redialActive.Load() != 0 {
					t.Fatal("retried despite changed conditions or leaked worker")
				}
			})
		})
	}
}

func TestRedialPlaybackRefusal(t *testing.T) {
	for _, refuseFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			redialEnv(t, true)
			before := RedialCount()
			RedialPlaybackWaiting = func(string) bool { return true }
			f := newFakeRedial()
			f.refuse = refuseFirst
			maybeRedial(torrent.PeerSourceTracker, f, testAddr)
			advanceRedial(redialDelay)
			f.mu.Lock()
			f.refuse = true
			f.mu.Unlock()
			advanceRedial(3 * time.Second)
			maybeRedial(torrent.PeerSourceTracker, f, testAddr)
			advanceRedial(5 * time.Second)
			want := 2
			if refuseFirst {
				want = 1
			}
			if len(f.adds()) != want || RedialCount()-before != int64(want-1) {
				t.Fatal("retried refusal or counted refused submission")
			}
		})
	}
}

// A close used to delete a hash's cooldown. A new torrent can have that
// same hash, so closing the old one must never restore a spent allowance.
func TestRedialCooldownOutlivesTorrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redialEnv(t, true)
		RedialPlaybackWaiting = func(string) bool { return true }
		old, next := newFakeRedial(), newFakeRedial()
		maybeRedial(torrent.PeerSourceTracker, old, testAddr)
		advanceRedial(redialDelay)
		close(old.closed)
		synctest.Wait()
		if redialActive.Load() != 0 {
			t.Fatal("close did not stop pending retry")
		}
		maybeRedial(torrent.PeerSourceTracker, next, testAddr)
		advanceRedial(time.Minute - time.Nanosecond)
		if len(old.adds()) != 1 || len(next.adds()) != 0 {
			t.Fatal("close reset cooldown or reused old torrent")
		}
		advanceRedial(time.Nanosecond)
		if _, ok := redialClaims.Load(next.hash); ok {
			t.Fatal("expired cooldown retained")
		}
		maybeRedial(torrent.PeerSourceTracker, next, testAddr)
		advanceRedial(3 * time.Second)
		if len(next.adds()) != 2 {
			t.Fatal("new torrent did not receive fresh allowance")
		}
	})
}

func TestRedialAdmissionBoundAndIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redialEnv(t, true)
		peers := make([]*fakeRedial, redialLimit+1)
		for i := range peers {
			f := newFakeRedial()
			f.hash[0] = byte(i)
			peers[i] = f
			maybeRedial(torrent.PeerSourceTracker, f, testAddr)
		}
		if redialActive.Load() != redialLimit {
			t.Fatal("wrong concurrency cap")
		}
		close(peers[0].closed)
		synctest.Wait()
		if redialActive.Load() != redialLimit-1 {
			t.Fatal("cancellation did not free a slot")
		}
		overflow := peers[redialLimit]
		if _, ok := redialClaims.Load(overflow.hash); ok {
			t.Fatal("overflow retained a claim")
		}
		maybeRedial(torrent.PeerSourceTracker, overflow, testAddr)
		advanceRedial(redialDelay)
		if len(peers[0].adds()) != 0 || redialActive.Load() != 0 {
			t.Fatal("cancelled worker ran or leaked")
		}
		for _, f := range peers[1:] {
			if len(f.adds()) != 1 {
				t.Fatal("unrelated admitted hash lost its attempt")
			}
		}
		next := newFakeRedial()
		next.hash = peers[0].hash
		maybeRedial(torrent.PeerSourceTracker, next, testAddr)
		advanceRedial(redialDelay)
		if len(next.adds()) != 1 {
			t.Fatal("unspent allowance was lost on cancellation")
		}
	})
}

func TestRedialLosesDemandDuringEngineCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		redialEnv(t, true)
		f := newFakeRedial()
		waiting := true
		RedialPlaybackWaiting = func(string) bool {
			f.onMissing = func() { waiting = false }
			return waiting
		}
		maybeRedial(torrent.PeerSourceTracker, f, testAddr)
		advanceRedial(3 * time.Second)
		if waiting || len(f.adds()) != 1 {
			t.Fatal("retried after playback stopped during the engine snapshot")
		}
	})
}
