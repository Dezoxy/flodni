package torr

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/torr/storage/torrstor"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	engineStorage "github.com/anacrolix/torrent/storage"
)

func newStoredPeerTestClient(t *testing.T, storage engineStorage.ClientImpl, seed bool) *torrent.Client {
	t.Helper()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage, cfg.ListenPort = storage, 0
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
	cfg.DisableTrackers, cfg.NoDHT, cfg.DisablePEX, cfg.NoDefaultPortForwarding = true, true, true, true
	cfg.DisableIPv6, cfg.DisableUTP, cfg.Seed = true, true, seed
	client, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

func TestStoredV1PeerTriggersOnlySelectedCrossFileAndFinalPieces(t *testing.T) {
	oldSettings := settings.BTsets
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() { settings.BTsets = oldSettings })
	const pieceSize = 16 << 10
	const prefix = pieceSize - 3
	const fileSize = pieceSize + 2
	zData := bytes.Repeat([]byte{0x7a}, prefix)
	aData := bytes.Repeat([]byte{0x61}, fileSize)
	bData := bytes.Repeat([]byte{0x62}, fileSize)
	info := metainfo.Info{
		Name: "peer-piece", PieceLength: pieceSize,
		Files: []metainfo.FileInfo{
			{Path: []string{"z"}, Length: prefix},
			{Path: []string{"a"}, Length: fileSize},
			{Path: []string{"b"}, Length: fileSize},
		},
	}
	rawData := append(append(append([]byte(nil), zData...), aData...), bData...)
	if len(rawData) != 3*pieceSize+1 {
		t.Fatal("fixture must have a one-byte final piece")
	}
	hash, raw := storedPieceFixtureInfo(t, info, rawData)
	stored := []*state.TorrentFileStat{
		{Id: 1, Path: "peer-piece/a", Length: fileSize},
		{Id: 2, Path: "peer-piece/b", Length: fileSize},
		{Id: 3, Path: "peer-piece/z", Length: prefix},
	}
	a, err := newStoredV1File(t.Context(), hash, 1, fileSize, raw, stored)
	if err != nil {
		t.Fatal(err)
	}
	b, err := newStoredV1File(t.Context(), hash, 2, fileSize, raw, stored)
	if err != nil {
		t.Fatal(err)
	}
	seedDir := t.TempDir()
	root := filepath.Join(seedDir, info.Name)
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"z": zData, "a": aData, "b": bData} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	seed := newStoredPeerTestClient(t, engineStorage.NewFile(seedDir), true)
	meta := &metainfo.MetaInfo{InfoBytes: raw}
	seeded, err := seed.AddTorrent(meta)
	if err != nil {
		t.Fatal(err)
	}
	seeded.VerifyData()
	until := time.Now().Add(5 * time.Second)
	for seeded.BytesCompleted() != seeded.Length() {
		if time.Now().After(until) {
			t.Fatal("seeder data did not verify")
		}
		time.Sleep(time.Millisecond)
	}

	storage := torrstor.NewStorage(8 * pieceSize)
	t.Cleanup(func() { _ = storage.Close() })
	leecher := newStoredPeerTestClient(t, storage, false)
	live, err := leecher.AddTorrent(meta)
	if err != nil {
		t.Fatal(err)
	}
	cache := storage.GetCache(hash)
	if cache == nil {
		t.Fatal("no RAM cache")
	}
	cache.SetTorrent(live)
	wrapper := &Torrent{Torrent: live, Stat: state.TorrentWorking, cache: cache}
	btsMu.Lock()
	old := bts
	bts = &BTServer{client: leecher, storage: storage, torrents: map[metainfo.Hash]*Torrent{hash: wrapper}}
	btsMu.Unlock()
	t.Cleanup(func() { InitApiHelper(old) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	aSource, err := OpenStoredV1Peer(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	bSource, err := OpenStoredV1Peer(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if files := live.Files(); files[0].Path() != "peer-piece/z" ||
		files[1].Path() != "peer-piece/a" || wrapper.cachedFileStats != nil {
		t.Fatal("opening the maintenance source sorted the live file slice or built its ID table")
	}
	if issued, err := aSource.TriggerPiece(ctx, 3); issued || !errors.Is(err, ErrStoredPieceUnavailable) {
		t.Fatalf("out-of-file piece: issued=%v err=%v", issued, err)
	}
	if count := live.AddClientPeer(seed); count == 0 {
		t.Fatal("the test seeder has no listen address")
	}
	before, ok := aSource.PayloadBytes()
	if !ok {
		t.Fatal("payload baseline unavailable")
	}
	if issued, err := aSource.TriggerPiece(ctx, 0); !issued || err != nil {
		t.Fatalf("cross-file first piece: issued=%v err=%v", issued, err)
	}
	front := make([]byte, 3)
	if !aSource.ReadResident(front, 0) || string(front) != "aaa" {
		t.Fatalf("cross-file resident bytes: %q", front)
	}

	if issued, err := bSource.TriggerPiece(ctx, 3); !issued || err != nil {
		t.Fatalf("one-byte final piece: issued=%v err=%v", issued, err)
	}
	tail := make([]byte, 1)
	if !bSource.ReadResident(tail, fileSize-1) || tail[0] != 0x62 {
		t.Fatalf("final resident byte: %q", tail)
	}
	// Permit outstanding loopback traffic to arrive before checking the
	// unrequested pieces and payload. Neither neighboring piece may be raised.
	time.Sleep(50 * time.Millisecond)
	for _, index := range []int{1, 2} {
		state := live.PieceState(index)
		if state.Complete || state.Priority != torrent.PiecePriorityNone || live.PieceBytesMissing(index) != pieceSize {
			t.Fatalf("unrequested piece %d: %+v, missing=%d", index, state, live.PieceBytesMissing(index))
		}
	}
	if after, ok := bSource.PayloadBytes(); !ok || after-before != pieceSize+1 {
		t.Fatalf("observed payload before=%d after=%d meter=%v", before, after, ok)
	}
	if cache.GetUseReaders() != 0 || !wrapper.expiredTime.IsZero() {
		t.Fatal("maintenance registered a playback cache reader or extended expiry")
	}

	wrapper.muTorrent.Lock()
	// Both episodes have the same size, so length alone cannot detect this.
	wrong := *stored[0]
	wrong.Path = stored[1].Path
	wrapper.cachedFileStats = []*state.TorrentFileStat{&wrong, stored[1], stored[2]}
	wrapper.muTorrent.Unlock()
	if _, err := OpenStoredV1Peer(ctx, a); !errors.Is(err, ErrStoredPieceUnavailable) {
		t.Fatalf("accepted stale same-size live ID: err=%v", err)
	}
	// Loss of the live binding alone is not proof that the pinned engine
	// generation has stopped receiving data.
	btsMu.Lock()
	active := bts
	bts = nil
	btsMu.Unlock()
	_, detachedMeter := bSource.FinalPayloadBytes()
	btsMu.Lock()
	bts = active
	btsMu.Unlock()
	if detachedMeter {
		t.Fatal("accepted final meter for an unbound generation that was not closed")
	}

	live.Drop()
	if _, ok := bSource.PayloadBytes(); ok {
		t.Fatal("reported a usable meter on a closed generation")
	}
	if after, ok := bSource.FinalPayloadBytes(); !ok || after-before != pieceSize+1 {
		t.Fatalf("final closed-generation payload before=%d after=%d meter=%v", before, after, ok)
	}
	if issued, err := bSource.TriggerPiece(ctx, 3); issued || !errors.Is(err, ErrStoredPieceUnavailable) {
		t.Fatalf("trigger on closed generation: issued=%v err=%v", issued, err)
	}

	replacement, err := leecher.AddTorrent(meta)
	if err != nil {
		t.Fatal(err)
	}
	replacement.AddWebSeeds([]string{"http://127.0.0.1:1/fixture/"})
	if after, ok := bSource.FinalPayloadBytes(); !ok || after-before != pieceSize+1 {
		t.Fatalf("replacement affected the original generation's final payload: %d, %v", after, ok)
	}
	replacement.Drop()
	webseedSource := &StoredV1Peer{live: replacement}
	if _, ok := webseedSource.FinalPayloadBytes(); ok {
		t.Fatal("reported final payload for a closed generation with potential webseed callbacks")
	}
}

func TestLoadStoredForSubtitlePassDoesNotWaitForLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	canceled, stop := context.WithCancel(ctx)
	stop()
	const hash = "0123456789abcdef0123456789abcdef01234567"
	lifeMu.Lock()
	defer lifeMu.Unlock()
	if _, _, err := LoadStoredForSubtitlePass(canceled, hash); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled load: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := LoadStoredForSubtitlePass(ctx, hash)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrTorrentLifecycleBusy) {
			t.Fatalf("busy lifecycle returned %v, want ErrTorrentLifecycleBusy", err)
		}
	case <-ctx.Done():
		t.Fatal("maintenance queued behind an existing lifecycle operation")
	}
}

func TestLoadStoredForSubtitlePassRejectsChangedMetainfo(t *testing.T) {
	warmupFixture(t)
	a := useFakeAdder(t, false)
	prev := newSubtitlePassTorrent
	newSubtitlePassTorrent = func(spec *torrent.TorrentSpec, bt *BTServer) (*Torrent, <-chan struct{}, error) {
		t, err := newTorrent(spec, bt)
		return t, nil, err
	}
	t.Cleanup(func() { newSubtitlePassTorrent = prev })
	raw := []byte("d4:name7:fixturee")
	hash := metainfo.HashBytes(raw)
	putRecord(hash, []byte("unrelated metainfo"), "changed record")
	if _, _, err := LoadStoredForSubtitlePass(t.Context(), hash.HexString()); !errors.Is(err, ErrInvalidRecord) || a.calls.Load() != 0 {
		t.Fatalf("changed record was used: err=%v adds=%d", err, a.calls.Load())
	}
	putRecord(hash, raw, "same record")
	if _, _, err := LoadStoredForSubtitlePass(t.Context(), hash.HexString()); err != nil || a.calls.Load() != 1 {
		t.Fatalf("valid stored record was not used: err=%v adds=%d", err, a.calls.Load())
	}
}

func TestLoadStoredForSubtitlePassReturnsCreatedGenerationOnCancel(t *testing.T) {
	warmupFixture(t)
	raw := []byte("d4:name7:fixturee")
	hash := metainfo.HashBytes(raw)
	putRecord(hash, raw, "fixture")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	closed := make(chan struct{})
	prev := newSubtitlePassTorrent
	newSubtitlePassTorrent = func(spec *torrent.TorrentSpec, bt *BTServer) (*Torrent, <-chan struct{}, error) {
		t := register(bt, spec)
		cancel()
		return t, closed, nil
	}
	t.Cleanup(func() { newSubtitlePassTorrent = prev })
	if _, created, err := LoadStoredForSubtitlePass(ctx, hash.HexString()); created != closed || !errors.Is(err, context.Canceled) {
		t.Fatalf("post-add cancellation: generation=%v err=%v", created, err)
	}
	if _, created, err := LoadStoredForSubtitlePass(t.Context(), hash.HexString()); created != nil || err != nil {
		t.Fatalf("reuse counted as another creation: generation=%v err=%v", created, err)
	}
}

func TestStoredV1PeerGenerationTracksActualEngineCreation(t *testing.T) {
	oldSettings := settings.BTsets
	settings.BTsets = &settings.BTSets{}
	t.Cleanup(func() { settings.BTsets = oldSettings })
	client := newStoredPeerTestClient(t, engineStorage.NewFile(t.TempDir()), false)
	bt := &BTServer{client: client, torrents: make(map[metainfo.Hash]*Torrent)}
	const pieceSize = 16 << 10
	private := true
	hash, raw := storedPieceFixtureInfo(t, metainfo.Info{
		Name: "generation", Length: pieceSize, PieceLength: pieceSize, Private: &private,
	}, make([]byte, pieceSize))
	spec := &torrent.TorrentSpec{InfoHash: hash, InfoBytes: raw}
	first, created, err := newTorrentWithGeneration(spec, bt)
	if err != nil || created == nil || created != first.UnderlyingTorrent().Closed() {
		t.Fatalf("new generation=%v err=%v", created, err)
	}
	second, reused, err := newTorrentWithGeneration(spec, bt)
	if err != nil || reused != nil || second != first {
		t.Fatalf("reused torrent=%v generation=%v err=%v", second == first, reused, err)
	}
	first.UnderlyingTorrent().Drop()
	select {
	case <-created:
	default:
		t.Fatal("returned generation did not close when its engine torrent dropped")
	}
}
