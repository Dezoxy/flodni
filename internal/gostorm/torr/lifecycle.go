package torr

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"flodni/internal/gostorm/log"
	"flodni/internal/gostorm/settings"
)

// lifeMu serialises the three things that decide whether a torrent exists: loading
// it from its record (LoadStored, AddTorrent), saving it (saveTorrentToDB,
// SetTorrent) and removing it (RemTorrent). Without it a removal can run between a
// wake's read of the record and its add, or between an idle close's save and the
// removal, and the torrent comes back from the dead with a record of its own.
//
// Lock order: lifeMu is taken before btsMu, and never while holding btsMu,
// BTServer.mu or a Torrent's muTorrent. Nothing under it waits for metadata,
// deletes files or calls warmup.RemoveHash.
var lifeMu = make(lifecycleGate, 1)

// All operations contend for the same slot. A queued wake can leave the wait
// directly, without a helper goroutine that could acquire it after cancellation.
type lifecycleGate chan struct{}

func (g lifecycleGate) Lock()   { g <- struct{}{} }
func (g lifecycleGate) Unlock() { <-g }

func (g lifecycleGate) TryLock() bool {
	select {
	case g <- struct{}{}:
		return true
	default:
		return false
	}
}

func (g lifecycleGate) LockContext(ctx context.Context) error {
	done := ctx.Done()
	select {
	case g <- struct{}{}:
		return nil
	case <-done:
		return ctx.Err()
	default:
	}
	// Count only contended admission. The lookup and any activation happen
	// after the wait ends and cannot change its outcome.
	started := lifecycleWaits.Start()
	select {
	case g <- struct{}{}:
		lifecycleWaits.Finish(started, nil)
		return nil
	case <-done:
		err := ctx.Err()
		lifecycleWaits.Finish(started, err)
		return err
	}
}

// newTorrent is how the lifecycle adds a torrent to the engine; tests replace it.
var newTorrent = NewTorrent
var newSubtitlePassTorrent = newTorrentWithGeneration
var lookupForWake = settings.LookupTorrent

// ErrNotStored means the engine keeps no record of the hash, so
// a wake refused it. A bare magnet for such a hash would be added with the public
// trackers and the DHT, and a private torrent (BEP 27) must never get those
// (hard rule 3).
var ErrNotStored = errors.New("the engine does not store this torrent")

// These local failures give no evidence about the swarm or a missing key.
var (
	ErrInvalidWake      = errors.New("invalid stored wake request")
	ErrInvalidRecord    = settings.ErrInvalidRecord
	ErrStoreUnavailable = settings.ErrStoreUnavailable
)

// ErrEngineNotReady means the engine is not up yet, so nothing can be said about
// whether the hash is stored. It is transient and deliberately not an ErrNotStored:
// no caller may record it as "not stored", latch it, or ask an operator to re-add
// anything because of it.
var ErrEngineNotReady = errors.New("the engine is not ready yet")

// ErrTorrentLifecycleBusy means a maintenance wake yielded without entering
// the lifecycle lock or making a claim about the torrent's reachability.
var ErrTorrentLifecycleBusy = errors.New("torrent lifecycle busy")

var (
	engineReady     = make(chan struct{})
	engineReadyOnce sync.Once
)

// markEngineReady closes the ready signal, once: the engine's client is up.
func markEngineReady() { engineReadyOnce.Do(func() { close(engineReady) }) }

// WaitEngineReady blocks until the engine is up or the bound passes, and reports
// which. It returns at once when the engine already is.
func WaitEngineReady(bound time.Duration) bool { return waitSignal(engineReady, bound) }

func waitSignal(ready <-chan struct{}, bound time.Duration) bool {
	select {
	case <-ready:
		return true
	default:
	}
	t := time.NewTimer(bound)
	defer t.Stop()
	select {
	case <-ready:
		return true
	case <-t.C:
		return false
	}
}

// LoadStored wakes a torrent the engine closed, from its stored record only. It
// returns the wrapper the engine already holds, else adds one from the record's own
// spec (its metainfo, trackers and peers; no magnet is parsed) and restores what
// the record kept besides. Only a missing key returns ErrNotStored. An
// unreadable store or invalid record never authorizes a fallback add.
func LoadStored(hashHex string) (*Torrent, error) {
	return LoadStoredContext(context.Background(), hashHex)
}

// LoadStoredContext lets a cancelled wake leave the lifecycle queue. If
// cancellation races admission, loadStoredLocked checks again under the gate
// and before activation. Once the engine starts adding, the operation finishes.
func LoadStoredContext(ctx context.Context, hashHex string) (*Torrent, error) {
	hash, ok := parseHash(hashHex)
	if !ok {
		return nil, ErrInvalidWake
	}
	if err := lifeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer lifeMu.Unlock()
	t, _, err := loadStoredLocked(ctx, hash, false)
	return t, err
}

// SubtitlePassCanWake checks for existing lifecycle contention without waiting.
// The actual wake must still acquire the lock again after the durable debit.
func SubtitlePassCanWake() bool {
	if !lifeMu.TryLock() {
		return false
	}
	lifeMu.Unlock()
	return true
}

// LoadStoredForSubtitlePass uses the same stored-only load, but an explicit
// maintenance attempt does not queue behind another lifecycle operation. The
// generation signal is preserved if cancellation follows engine creation.
func LoadStoredForSubtitlePass(ctx context.Context, hashHex string) (*Torrent, <-chan struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	hash, ok := parseHash(hashHex)
	if !ok {
		return nil, nil, ErrInvalidWake
	}
	if !lifeMu.TryLock() {
		return nil, nil, ErrTorrentLifecycleBusy
	}
	defer lifeMu.Unlock()
	t, created, err := loadStoredLocked(ctx, hash, true)
	if err != nil {
		return nil, created, err
	}
	if err := ctx.Err(); err != nil {
		return nil, created, err
	}
	return t, created, nil
}

func loadStoredLocked(ctx context.Context, hash metainfo.Hash, maintenance bool) (*Torrent, <-chan struct{}, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	btsMu.RLock()
	localBts := bts
	btsMu.RUnlock()
	if localBts == nil {
		// No engine yet: nothing may be added, but this says nothing about the hash.
		return nil, nil, ErrEngineNotReady
	}
	if held := localBts.GetTorrent(hash); held != nil {
		return held, nil, nil
	}
	rec, err := storedForWake(hash, maintenance)
	if err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var t *Torrent
	var created <-chan struct{}
	if maintenance {
		t, created, err = newSubtitlePassTorrent(rec.TorrentSpec, localBts)
	} else {
		t, err = newTorrent(rec.TorrentSpec, localBts)
	}
	if err != nil {
		log.TLogln("error load stored torrent:", err)
		return nil, created, err
	}
	t.Title = rec.Title
	t.Poster = rec.Poster
	t.Data = rec.Data
	t.Size = rec.Size
	t.Timestamp = rec.Timestamp
	t.Category = rec.Category
	return t, created, nil
}

// StoredStatus checks the same record as playback without activating it.
func StoredStatus(hashHex string) error {
	hash, ok := parseHash(hashHex)
	if !ok {
		return ErrInvalidWake
	}
	_, err := storedForWake(hash, false)
	return err
}

func storedForWake(hash metainfo.Hash, maintenance bool) (*settings.TorrentDB, error) {
	limit := 0
	if maintenance {
		limit = storedMaxRecordBytes
	}
	rec, err := lookupForWake(hash, limit)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, ErrNotStored
	}
	// A bare magnet could enable discovery before its private flag is known.
	// Verify the exact bytes that will reach the client, including on playback.
	var info metainfo.Info
	if len(rec.InfoBytes) == 0 || maintenance && len(rec.InfoBytes) > storedMaxInfoBytes ||
		metainfo.HashBytes(rec.InfoBytes) != hash || bencode.Unmarshal(rec.InfoBytes, &info) != nil ||
		torrent.ValidateInfo(&info) != nil {
		return nil, ErrInvalidRecord
	}
	return rec, nil
}

// AddStreamTorrent is for an authorized stream whose first lookup found
// no record. Repeat the decision under lifeMu: a late record takes precedence
// over the link, and only a confirmed absence permits starting from the link.
func AddStreamTorrent(ctx context.Context, spec *torrent.TorrentSpec, title, poster, data, category string) (*Torrent, error) {
	if err := lifeMu.LockContext(ctx); err != nil {
		return nil, err
	}
	defer lifeMu.Unlock()
	t, _, err := loadStoredLocked(ctx, spec.InfoHash, false)
	if err != ErrNotStored {
		return t, err
	}
	btsMu.RLock()
	server := bts
	btsMu.RUnlock()
	if server == nil {
		return nil, ErrEngineNotReady
	}
	// A request can end during the final check for a stored record.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t, err = newTorrent(spec, server)
	if err != nil {
		return nil, err
	}
	setAddDetails(t, nil, title, poster, data, category)
	return t, nil
}

// addUnderLock is AddTorrent's first half: it fills the spec from the record and
// adds the torrent, as one step against a removal.
func addUnderLock(spec *torrent.TorrentSpec) (*Torrent, error) {
	lifeMu.Lock()
	defer lifeMu.Unlock()

	// V255: Inject cached InfoBytes + PeerAddrs from DB to skip metadata re-fetch
	// and peer discovery. Magnet links always have InfoBytes=nil and PeerAddrs=nil.
	// If this torrent was previously saved, the DB has both — inject them so
	// GotInfo() fires immediately and peers connect without waiting for tracker/DHT.
	if cached := GetTorrentDB(spec.InfoHash); cached != nil && cached.TorrentSpec != nil {
		// Decided before the injection below: the record's metainfo and the request's
		// both have to show a public torrent, and no metainfo is not public.
		recordPublic := infoBytesPublic(cached.TorrentSpec.InfoBytes) &&
			(len(spec.InfoBytes) == 0 || infoBytesPublic(spec.InfoBytes))
		if len(spec.InfoBytes) == 0 && len(cached.TorrentSpec.InfoBytes) > 0 {
			spec.InfoBytes = cached.TorrentSpec.InfoBytes
		}
		if len(spec.PeerAddrs) == 0 && len(cached.TorrentSpec.PeerAddrs) > 0 {
			spec.PeerAddrs = cached.TorrentSpec.PeerAddrs
		}
		if recordPublic {
			// The trackers the torrent was first added with come back too.
			spec.Trackers = mergeTrackerTiers(spec.Trackers, cached.TorrentSpec.Trackers)
		} else {
			// A private torrent's trackers are its record's alone (hard rule 3): a link
			// or a file for a stored hash must not give it, or the record it is saved
			// into, a foreign tracker. Re-adding with new trackers is remove, then add.
			if n := countNewTrackers(spec.Trackers, cached.TorrentSpec.Trackers); n > 0 {
				log.TLogln("add: ignored", n, "request trackers for a stored torrent that is not public")
			}
			spec.Trackers = cached.TorrentSpec.Trackers
		}
	}

	btsMu.RLock()
	localBts := bts
	btsMu.RUnlock()

	return newTorrent(spec, localBts)
}
