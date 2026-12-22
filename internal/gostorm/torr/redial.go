package torr

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"

	"flodni/internal/gostorm/log"
)

// Redial of a dropped only peer (opt-in, redial_dropped_peer, off by default).
//
// The engine does not keep a dropped peer to redial, and floors a tracker's announce
// interval at one minute, so a private torrent whose one seeder drops waits up to a
// minute for the next announce to hear of it again. With the switch on, the address of
// a connection that this torrent dialed from its own tracker is added back to the same
// torrent after three seconds when no other peer is connected. Playback still
// waiting can get one more attempt with that address 2.5 seconds later.
// No DHT lookup, no PEX, no public tracker, no address from anywhere
// but the connection that dropped. A torrent that is not private is left to its own
// discovery, and so is a connection that came from any other source.
//
// To keep a seeder that drops again at once from being redialed in a loop, a torrent
// gets at most one sequence per redialMinGap, the announce floor.

// RedialDroppedPeer reads the switch at admission and before each submission.
// Called under engine locks at admission, so it must be a nonblocking load.
// The daemon sets both hooks once at startup. A nil hook is off.
var RedialDroppedPeer func() bool

// RedialPlaybackWaiting reports confirmed playback waiting for this hex hash.
// Called only by a worker, outside engine and admission locks.
var RedialPlaybackWaiting func(hash string) bool

const (
	redialRetryDelay = 2500 * time.Millisecond
	redialMinGap     = time.Minute
	redialLimit      = 16
)

var (
	redialDelay  = 3 * time.Second // shorter in tests
	redials      atomic.Int64
	redialWG     sync.WaitGroup // tests wait for in-flight work
	redialActive atomic.Int32
	redialClaims sync.Map // metainfo.Hash -> *byte, one token per sequence
)

// RedialCount is how many peers the redial has added back since start, for
// /metrics/prometheus.
func RedialCount() int64 { return redials.Load() }

// redialSource reports whether a connection discovered by src may be redialed: only
// one that the torrent's own tracker gave us. A peer found through the DHT, PEX, a
// hole-punch, a direct add or an incoming connection (whose remote port is not a
// listening one) never is.
func redialSource(src torrent.PeerSource) bool {
	return src == torrent.PeerSourceTracker
}

// redialTarget is the part of an engine torrent the redial asks about, so a test can
// stand in for it.
type redialTarget interface {
	Hash() metainfo.Hash
	Private() bool
	Peers() (active, pending, halfOpen int)
	BytesMissing() int64
	Closed() <-chan struct{}
	// AddPeer returns how many peers the torrent took (0 for an address it already
	// knows or refuses).
	AddPeer(addr torrent.PeerRemoteAddr) int
}

// engineTorrent adapts an engine torrent. Every method but Hash and Closed takes the
// engine's client lock, so none may run inside the engine's callbacks.
type engineTorrent struct{ t *torrent.Torrent }

func (e engineTorrent) Hash() metainfo.Hash { return e.t.InfoHash() }

// Private is false until the metadata is known: an unknown torrent is never redialed.
func (e engineTorrent) Private() bool {
	info := e.t.Info()
	return info != nil && info.Private != nil && *info.Private
}
func (e engineTorrent) Peers() (active, pending, halfOpen int) {
	stats := e.t.Stats()
	return stats.ActivePeers, stats.PendingPeers, stats.HalfOpenPeers
}
func (e engineTorrent) BytesMissing() int64     { return e.t.BytesMissing() }
func (e engineTorrent) Closed() <-chan struct{} { return e.t.Closed() }

// AddPeer hands the address back to the torrent as what it was: a tracker's peer.
func (e engineTorrent) AddPeer(addr torrent.PeerRemoteAddr) int {
	return e.t.AddPeers([]torrent.PeerInfo{{Addr: addr, Source: torrent.PeerSourceTracker}})
}

// onPeerConnClosed is the engine's PeerConnClosed callback. It runs inside the engine
// with its locks possibly held: it reads fields and returns, and the work is a
// goroutine.
func onPeerConnClosed(pc *torrent.PeerConn) {
	t := pc.Torrent()
	if t == nil || pc.RemoteAddr == nil {
		return
	}
	maybeRedial(pc.Discovery, engineTorrent{t}, pc.RemoteAddr)
}

// Claim one slot and one tracker address before spawning work. The callback
// never waits for a slot, queries engine state or scans cooling hashes.
func maybeRedial(src torrent.PeerSource, t redialTarget, addr torrent.PeerRemoteAddr) {
	if addr == nil || !redialSource(src) || !redialEnabled(t) {
		return
	}
	hash := t.Hash()
	if _, busy := redialClaims.Load(hash); busy {
		return
	}
	if redialActive.Add(1) > redialLimit {
		redialActive.Add(-1)
		return
	}
	token := new(byte)
	if _, busy := redialClaims.LoadOrStore(hash, token); busy {
		redialActive.Add(-1)
		return
	}
	release := func() { redialClaims.CompareAndDelete(hash, token) }
	redialWG.Go(func() {
		defer redialActive.Add(-1)
		if !waitRedial(t, redialDelay) || !redialEligible(t, false) {
			release() // no submission, so nothing to rate limit
			return
		}

		// The first submission spends the hash's allowance, even on refusal
		// or close. Keep ownership through the retry, then retire only this
		// token. The timer retains neither the torrent nor its address.
		until := time.Now().Add(redialMinGap)
		defer func() { time.AfterFunc(time.Until(until), release) }()
		if !submitRedial(t, addr) || RedialPlaybackWaiting == nil {
			return
		}
		if !waitRedial(t, redialRetryDelay) {
			return
		}
		// Avoid taking engine locks for idle torrents. The engine snapshots
		// can block, so also confirm demand again just before submission.
		waiting, key := RedialPlaybackWaiting, hash.HexString()
		if waiting != nil && waiting(key) && redialEligible(t, true) &&
			waiting(key) && time.Now().Before(until) && redialEnabled(t) {
			submitRedial(t, addr)
		}
	})
}

func redialEnabled(t redialTarget) bool {
	if RedialDroppedPeer == nil || !RedialDroppedPeer() {
		return false
	}
	select {
	case <-t.Closed():
		return false
	default:
		return true
	}
}

func waitRedial(t redialTarget, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-t.Closed():
		return false
	case <-timer.C:
		return redialEnabled(t)
	}
}

// Recheck after the playback probe and after taking engine snapshots.
// The original attempt only requires zero active peers. The extra one
// also yields to any queued address or dial already in progress.
func redialEligible(t redialTarget, retry bool) bool {
	if !redialEnabled(t) || !t.Private() {
		return false
	}
	active, pending, halfOpen := t.Peers()
	return active == 0 && (!retry || (pending == 0 && halfOpen == 0)) &&
		t.BytesMissing() > 0 && redialEnabled(t)
}

func submitRedial(t redialTarget, addr torrent.PeerRemoteAddr) bool {
	if t.AddPeer(addr) == 0 {
		return false
	}
	redials.Add(1)
	log.TLogln("redial: re-added the only peer of a private torrent")
	return true
}
