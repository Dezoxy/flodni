package torrent

import (
	"testing"
	"time"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

// A failed metadata attempt must not replace the channel GotInfo() handed out: whoever took it
// before the failure waits on it, and only a channel that stays can be closed by the retry that
// succeeds.
func TestMetadataRetryKeepsGotInfoChannel(t *testing.T) {
	cfg := NewDefaultClientConfig()
	cfg.DataDir = t.TempDir()
	cfg.DefaultStorage = storage.NewFile(cfg.DataDir)
	cfg.ListenHost = func(string) string { return "127.0.0.1" }
	cfg.ListenPort = 0
	cfg.NoDefaultPortForwarding = true
	cfg.DisableTrackers = true
	cfg.DisableIPv6 = true
	cfg.NoDHT = true
	cl, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })

	const pieces = 2
	infoBytes, err := bencode.Marshal(metainfo.Info{Name: "retry", Length: 32768 * pieces, PieceLength: 32768, Pieces: make([]byte, 20*pieces)})
	if err != nil {
		t.Fatal(err)
	}
	tor, _ := cl.AddTorrentInfoHash(metainfo.HashBytes(infoBytes))
	ch := tor.GotInfo()
	select {
	case <-ch:
		t.Fatal("setup: info is known before any metadata arrived")
	default:
	}

	// Every metadata chunk is in, but the bytes do not hash to the info hash.
	cl.lock()
	if err := tor.setMetadataSize(len(infoBytes)); err != nil {
		cl.unlock()
		t.Fatal(err)
	}
	tor.saveMetadataPiece(0, make([]byte, len(infoBytes)))
	err = tor.maybeCompleteMetadata()
	cl.unlock()
	if err == nil {
		t.Fatal("metadata with the wrong hash was accepted")
	}
	select {
	case <-ch:
		t.Fatal("a failed attempt closed the channel")
	default:
	}

	if err := tor.SetInfoBytes(infoBytes); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the channel taken before the failed attempt stayed open after the retry succeeded")
	}
	if tor.GotInfo() != ch {
		t.Fatal("GotInfo() returned a different channel after a failed attempt")
	}
}
