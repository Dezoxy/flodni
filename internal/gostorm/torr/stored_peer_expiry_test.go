package torr

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
)

// No seeder or transport is needed to exercise a raw read waiting for one piece.
func storedPeerExpiryFixture(t *testing.T) (*StoredV1Peer, *Torrent) {
	t.Helper()
	const pieceSize = 16 << 10
	prevSettings, prevReadOnly := settings.BTsets, settings.ReadOnly
	settings.BTsets, settings.ReadOnly = &settings.BTSets{CacheSize: 8 * pieceSize}, false
	t.Cleanup(func() { settings.BTsets, settings.ReadOnly = prevSettings, prevReadOnly })
	setHoldExpiry(t, nil)
	info := metainfo.Info{Name: "pending-piece.mkv", PieceLength: pieceSize, Length: pieceSize}
	hash, raw := storedPieceFixtureInfo(t, info, bytes.Repeat([]byte{0x61}, pieceSize))
	file, err := newStoredV1File(t.Context(), hash, 1, pieceSize, raw,
		[]*state.TorrentFileStat{{Id: 1, Path: info.Name, Length: pieceSize}})
	if err != nil {
		t.Fatal(err)
	}
	storage := torrstor.NewStorage(8 * pieceSize)
	t.Cleanup(func() { _ = storage.Close() })
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = storage
	cfg.DisableTrackers, cfg.NoDHT, cfg.DisablePEX, cfg.NoDefaultPortForwarding = true, true, true, true
	cfg.DisableTCP, cfg.DisableUTP = true, true
	client, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	meta := &metainfo.MetaInfo{InfoBytes: raw}
	live, err := client.AddTorrent(meta)
	if err != nil {
		t.Fatal(err)
	}
	cache := storage.GetCache(hash)
	if cache == nil {
		t.Fatal("no RAM cache")
	}
	cache.SetTorrent(live)
	server := &BTServer{client: client, storage: storage, torrents: make(map[metainfo.Hash]*Torrent)}
	wrapper := &Torrent{
		Torrent: live, Stat: state.TorrentWorking, cache: cache, bt: server,
		// The engine identity is enough. An unset wrapper spec keeps the
		// fixture away from settings persistence during automatic close.
		expiredTime: time.Unix(0, 0), // elapsed on both the real and synctest clocks
	}
	server.torrents[hash] = wrapper
	btsMu.Lock()
	old := bts
	bts = server
	btsMu.Unlock()
	t.Cleanup(func() { InitApiHelper(old) })

	src, err := OpenStoredV1Peer(t.Context(), file)
	if err != nil {
		t.Fatal(err)
	}
	return src, wrapper
}

type storedDemandResult struct {
	issued bool
	err    error
}

func startPendingStoredDemand(t *testing.T, src *StoredV1Peer, ctx context.Context) <-chan storedDemandResult {
	t.Helper()
	result := make(chan storedDemandResult, 1)
	go func() {
		issued, err := src.TriggerPiece(ctx, 0)
		result <- storedDemandResult{issued, err}
	}()
	timer := time.NewTicker(time.Millisecond)
	defer timer.Stop()
	for src.live.PieceState(0).Priority == torrent.PiecePriorityNone {
		select {
		case got := <-result:
			t.Fatalf("read returned before piece demand became active: %+v", got)
		case <-ctx.Done():
			t.Fatal("no piece demand before test deadline")
		case <-timer.C:
		}
	}
	return result
}

func awaitStoredDemand(t *testing.T, done <-chan storedDemandResult) storedDemandResult {
	t.Helper()
	select {
	case got := <-done:
		return got
	case <-time.After(5 * time.Second):
		t.Fatal("piece demand did not return")
		return storedDemandResult{}
	}
}

// A held tick launches AdjustRA, which reads the fixture's global settings.
// Join it before cleanup restores those settings. Keep the pending read and
// its real deadline outside the bubble.
func tickActiveStoredPiece(t *testing.T, wrapper *Torrent) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		if !wrapper.expiredTime.Before(time.Now()) {
			t.Fatal("idle timer must have elapsed before the active tick")
		}
		wrapper.UpdateStats()
	})
}

func TestActiveStoredPieceSurvivesElapsedIdleAndExpiresOnCancel(t *testing.T) {
	src, wrapper := storedPeerExpiryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := startPendingStoredDemand(t, src, ctx)
	idle := wrapper.expiredTime
	tickActiveStoredPiece(t, wrapper)
	if src.closed() || !src.Current() {
		t.Fatal("automatic idle expiry closed an actively demanded piece")
	}
	if wrapper.expiredTime != idle || src.cache.GetUseReaders() != 0 {
		t.Fatal("active demand changed the ordinary expiry or playback-reader count")
	}
	cancel()
	got := awaitStoredDemand(t, result)
	if !got.issued || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("canceled demand: %+v", got)
	}
	wrapper.UpdateStats()
	if !src.closed() || src.Current() {
		t.Fatal("canceled demand left a keepalive past the original idle deadline")
	}
}

func TestStoredPieceDiesAtDeadlineWithoutExtendingIdle(t *testing.T) {
	src, wrapper := storedPeerExpiryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result := startPendingStoredDemand(t, src, ctx)
	got := awaitStoredDemand(t, result)
	if !got.issued || !errors.Is(got.err, context.DeadlineExceeded) {
		t.Fatalf("deadline demand: %+v", got)
	}
	wrapper.UpdateStats()
	if !src.closed() {
		t.Fatal("deadline left a hold beyond the original idle deadline")
	}
}

func TestExplicitCloseIgnoresActiveStoredPiece(t *testing.T) {
	src, wrapper := storedPeerExpiryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := startPendingStoredDemand(t, src, ctx)
	if !src.server.RemoveTorrent(wrapper.Hash()) || !src.closed() {
		t.Fatal("an active maintenance piece blocked explicit removal")
	}
	got := awaitStoredDemand(t, result)
	if !got.issued || !errors.Is(got.err, ErrStoredPieceUnavailable) {
		t.Fatalf("closed demand: %+v", got)
	}
}

func TestIdleExpiryCommitRefusesStoredPieceBeforeRemoval(t *testing.T) {
	src, wrapper := storedPeerExpiryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	lifeMu.Lock() // The committed idle decision cannot yet reach final removal.
	done := make(chan struct{})
	go func() {
		defer close(done)
		wrapper.UpdateStats()
	}()
	defer func() {
		lifeMu.Unlock()
		<-done
	}()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		wrapper.muTorrent.Lock()
		committed := wrapper.idleClosing
		wrapper.muTorrent.Unlock()
		if committed {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("expiry did not commit")
		case <-tick.C:
		}
	}
	if !src.Current() {
		t.Fatal("expected pinned generation still registered before final removal")
	}
	if _, err := OpenStoredV1Peer(ctx, src.file); !errors.Is(err, ErrTorrentLifecycleBusy) {
		t.Fatalf("new source did not report pending idle closure before grant: %v", err)
	}
	if issued, err := src.TriggerPiece(ctx, 0); issued || !errors.Is(err, ErrTorrentLifecycleBusy) {
		t.Fatalf("committed idle close admitted a new piece: issued=%v err=%v", issued, err)
	}
	if _, ok := src.PayloadBytes(); !ok {
		t.Fatal("idle commitment invalidated the pinned payload meter before close")
	}
	if priority := src.live.PieceState(0).Priority; priority != torrent.PiecePriorityNone {
		t.Fatalf("refused piece was prioritized: %v", priority)
	}
}

func TestStoredPieceExpiryGuardPinsGenerationAndDoesNotNest(t *testing.T) {
	src, wrapper := storedPeerExpiryFixture(t)
	if issued, err := src.TriggerPiece(t.Context(), 0); issued || !errors.Is(err, ErrStoredPieceUnavailable) {
		t.Fatalf("unbounded demand: issued=%v err=%v", issued, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stale := *src
	stale.live = &torrent.Torrent{}
	if stale.beginDemand(ctx.Done()) == nil {
		t.Fatal("different generation acquired protection for the current wrapper")
	}
	if err := src.beginDemand(ctx.Done()); err != nil {
		t.Fatalf("current generation failed to acquire protection: %v", err)
	}
	defer src.endDemand()
	if src.beginDemand(ctx.Done()) == nil {
		t.Fatal("second demand acquired the single maintenance slot")
	}
	wrapper.muTorrent.Lock()
	expired := wrapper.expired()
	wrapper.muTorrent.Unlock()
	if expired {
		t.Fatal("active registration did not block automatic expiry")
	}
	cancel()
	wrapper.muTorrent.Lock()
	expired = wrapper.expired()
	wrapper.muTorrent.Unlock()
	if !expired {
		t.Fatal("canceled context held expiry while reader cleanup was pending")
	}
}

func TestCommittedIdleCloseDoesNotRemoveReplacementWrapper(t *testing.T) {
	src, wrapper := storedPeerExpiryFixture(t)
	hash := wrapper.Hash()
	DropTorrent(hash.HexString())
	if !src.closed() {
		t.Fatal("explicit API drop did not close the original generation")
	}
	replacement := &Torrent{Stat: state.TorrentWorking}
	src.server.mu.Lock()
	src.server.torrents[hash] = replacement
	src.server.mu.Unlock()
	if closeExpiredWrapper(wrapper, hash) || src.server.GetTorrent(hash) != replacement || replacement.Stat != state.TorrentWorking {
		t.Fatal("old wrapper's idle decision closed a replacement")
	}
}

func TestActiveStoredPieceBecomesVerifiedAfterElapsedIdle(t *testing.T) {
	src, wrapper := storedPeerExpiryFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := startPendingStoredDemand(t, src, ctx)
	tickActiveStoredPiece(t, wrapper)
	if src.closed() {
		t.Fatal("automatic expiry closed the waiting piece")
	}
	data := bytes.Repeat([]byte{0x61}, int(src.file.PieceBytes(0)))
	if n, err := src.live.Piece(0).Storage().WriteAt(data, 0); n != len(data) || err != nil {
		t.Fatalf("write fixture piece: %d %v", n, err)
	}
	src.live.VerifyData()
	got := awaitStoredDemand(t, result)
	if !got.issued || got.err != nil {
		t.Fatalf("verified demand: %+v", got)
	}
	buffer := make([]byte, len(data))
	if !src.ReadResident(buffer, 0) || !bytes.Equal(buffer, data) {
		t.Fatal("completed demand did not return checksum-verified resident bytes")
	}
	wrapper.UpdateStats()
	if !src.closed() {
		t.Fatal("successful demand retained a keepalive past the original idle deadline")
	}
}
