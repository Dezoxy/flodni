package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/storage"
)

func sparseMixedFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "d.mkv")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0}, capacitySize-1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := overlayMixed(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestMixedSourceMatroska(t *testing.T) {
	header, tail := mixedHeader(), mixedTail()
	if len(header) >= 1024 || len(tail) != capacityChunk || !bytes.HasPrefix(header, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
		t.Fatal("invalid fixture length or EBML header")
	}
	segment := bytes.Index(header, []byte{0x18, 0x53, 0x80, 0x67}) + 9
	cluster := bytes.Index(header, []byte{0x1f, 0x43, 0xb6, 0x75})
	if cluster <= segment || cluster-segment > 255 {
		t.Fatal("missing or misplaced Cluster")
	}
	cue := subtitleElement("1c53bb6b", subtitleElement("bb", subtitleUint("b3", 0),
		subtitleElement("b7", subtitleUint("f7", 1), subtitleUint("f1", byte(cluster-segment)))))
	if !bytes.HasPrefix(tail, cue) || tail[len(cue)] != 0xec {
		t.Fatal("Cues must point to the first Cluster")
	}
	f, err := os.Open(sparseMixedFile(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || info.Size() != capacitySize {
		t.Fatal("fixture size changed")
	}
	for off, want := range map[int64][]byte{0: header, int64(len(header)): {0}, capacitySize - capacityChunk - 1: {0}, capacitySize - capacityChunk: tail} {
		got := make([]byte, len(want))
		if _, err := f.ReadAt(got, off); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("fixture mismatch at %d", off)
		}
	}
}

func TestMixedSourceRefusesEarlyTail(t *testing.T) {
	for _, cut := range []bool{false, true} {
		for _, piece := range []int{(capacitySize - capacityChunk) / pieceSize, capacitySize / pieceSize} {
			g, read := capacityFixture(t)
			g.mixed = &mixedSource{cut: cut}
			if err := read(piece); err != nil {
				t.Fatal(err)
			}
			g.armed.Store(true)
			if err := read(seekPiece); err != nil {
				t.Fatal(err)
			}
			if err := read(piece); err == nil || g.ctx.Err() == nil {
				t.Fatal("accepted early target read")
			}
		}
	}
}

func TestMixedSourceHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, read := capacityFixture(t)
		g.mixed = &mixedSource{}
		g.armed.Store(true)
		capacityMark(t, g, "viewer.seek")
		done := make(chan error, 2)
		for _, i := range []int{(capacitySize - capacityChunk) / pieceSize, capacitySize / pieceSize} {
			go func() { done <- read(i) }()
		}
		synctest.Wait()
		if _, err := os.Stat(filepath.Join(g.out, "source.held")); err != nil || len(done) > 0 {
			t.Fatal("missing or failed hold")
		}
		capacityMark(t, g, "viewer.release")
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(filepath.Join(g.out, "source.resumed")); err != nil {
			t.Fatal(err)
		}
	})
}

func mixedClient(t *testing.T, dir string, seed bool) *torrent.Client {
	t.Helper()
	cfg := torrent.NewDefaultClientConfig()
	cfg.SetListenAddr("127.0.0.1:0")
	cfg.NoDHT, cfg.DisablePEX, cfg.NoDefaultPortForwarding = true, true, true
	cfg.DisableIPv6, cfg.DisableUTP, cfg.DisableWebtorrent = true, true, true
	cfg.Seed = seed
	cfg.DefaultStorage = storage.NewFileWithCompletion(dir, storage.NewMapPieceCompletion())
	cl, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	return cl
}

// A second announce to the same loopback tracker speeds up this test only.
// The Docker case must rediscover D using the unmodified Core client.
func TestMixedSourceCut(t *testing.T) {
	path := sparseMixedFile(t)
	dir := filepath.Dir(path)
	mi, err := buildMetaInfo(path)
	if err != nil {
		t.Fatal(err)
	}
	base := storage.NewFileWithCompletion(dir, storage.NewMapPieceCompletion())
	t.Cleanup(func() { _ = base.Close() })
	cl := mixedClient(t, dir, true)
	tracker := httptest.NewServer(announceHandler(net.IPv4(127, 0, 0, 1).To4(), cl.LocalPort(), map[string]bool{mi.HashInfoBytes().HexString(): true}))
	t.Cleanup(tracker.Close)
	mi.Announce = tracker.URL + "/announce"
	g := newCapacityGate(t.Context(), t.TempDir())
	defer g.cancel(nil)
	g.mixed = &mixedSource{cut: true}
	spec, err := torrent.TorrentSpecFromMetaInfoErr(mi)
	if err != nil {
		t.Fatal(err)
	}
	spec.Storage = capacityStorage{base, g}
	spec.Trackers = nil
	d, _, err := cl.AddTorrentSpec(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitComplete(g.ctx, d, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	g.armed.Store(true)
	peer, err := mixedClient(t, t.TempDir(), false).AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	until := func(ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for !ok() {
			if time.Now().After(deadline) || g.ctx.Err() != nil {
				t.Fatalf("waiting for source transition: %v", context.Cause(g.ctx))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	marked := func(name string) bool { _, err := os.Stat(filepath.Join(g.out, name)); return err == nil }
	peer.DownloadPieces(0, 1)
	until(func() bool { return peer.PieceState(0).Complete })
	done := make(chan error, 1)
	go func() { done <- g.serveMixed(cl, d, spec) }()
	until(func() bool { return marked("source.ready") })
	capacityMark(t, g, "viewer.seek")
	until(func() bool { return marked("source.held") })
	if _, ok := cl.Torrent(mi.HashInfoBytes()); ok || len(d.PeerConns()) != 0 {
		t.Fatal("D remained available")
	}
	peer.DownloadPieces(255, 257)
	capacityMark(t, g, "viewer.release")
	until(func() bool { return marked("source.resumed") })
	peer.AddTrackers([][]string{{mi.Announce + "?test=resume"}})
	until(func() bool { return peer.PieceState(255).Complete && peer.PieceState(256).Complete })
	if marked("source.served") {
		t.Fatal("claimed receipt before viewer verification")
	}
	// A viewer can disconnect after verifying both pieces, before the
	// seeder samples the receipt. The upload evidence must survive it.
	restored, ok := cl.Torrent(mi.HashInfoBytes())
	if !ok {
		t.Fatal("missing restored D")
	}
	peer.Drop()
	until(func() bool { return restored.Stats().ActivePeers == 0 })
	capacityMark(t, g, "viewer.received")
	until(func() bool {
		select {
		case err := <-done:
			t.Fatalf("delivery rejected after disconnect: %v", err)
		default:
		}
		return marked("source.served")
	})
	g.cancel(nil)
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
