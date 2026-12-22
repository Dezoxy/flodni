package torrstor

import (
	"bytes"
	"context"
	"crypto/sha1"
	"io"
	"testing"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

type capturedPieceRead struct {
	torrent.Reader
	read func([]byte) (int, error)
}

func (r capturedPieceRead) ReadContext(_ context.Context, p []byte) (int, error) {
	return r.read(p)
}

func TestReadVerifiedContextRechecksTheCopiedBytes(t *testing.T) {
	const pieceSize = 16 << 10
	const firstFileSize = pieceSize - 2
	data := append(make([]byte, firstFileSize), []byte("abcdef")...)
	first := sha1.Sum(data[:pieceSize])
	second := sha1.Sum(data[pieceSize:])
	info, err := bencode.Marshal(metainfo.Info{
		Name:        "verified-read",
		PieceLength: pieceSize,
		Pieces:      append(first[:], second[:]...),
		Files: []metainfo.FileInfo{
			{Length: firstFileSize, Path: []string{"first"}},
			{Length: 6, Path: []string{"second"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	stor := NewStorage(4 * pieceSize)
	defer stor.Close()
	cfg := torrent.NewDefaultClientConfig()
	cfg.DefaultStorage = stor
	cfg.ListenPort = 0
	cfg.DisableTrackers, cfg.NoDHT, cfg.NoDefaultPortForwarding, cfg.DisableUTP = true, true, true, true
	client, err := torrent.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	live, err := client.AddTorrent(&metainfo.MetaInfo{InfoBytes: info})
	if err != nil {
		t.Fatal(err)
	}
	cache := stor.GetCache(live.InfoHash())
	if cache == nil {
		t.Fatal("no RAM cache")
	}
	cache.SetTorrent(live)
	file := live.Files()[1]
	if file.Offset() != firstFileSize {
		t.Fatalf("second file starts at %d, want %d", file.Offset(), firstFileSize)
	}
	verify := func(t *testing.T, index int) {
		t.Helper()
		live.Piece(index).VerifyData()
		// VerifyData can return after hashing but before marking completion.
		deadline := time.Now().Add(2 * time.Second)
		for !live.PieceState(index).Complete || !cache.pieces[index].Complete.Load() {
			if time.Now().After(deadline) {
				t.Fatalf("RAM piece %d was not verified", index)
			}
			time.Sleep(time.Millisecond)
		}
	}
	if n, err := live.Piece(0).Storage().WriteAt(data[:pieceSize], 0); n != pieceSize || err != nil {
		t.Fatalf("seed first RAM piece: n=%d err=%v", n, err)
	}
	verify(t, 0)

	for _, name := range []string{"matches both pieces", "evicted", "repopulated but incomplete", "different copy"} {
		t.Run(name, func(t *testing.T) {
			piece := cache.pieces[1]
			tail := data[pieceSize:]
			if n, err := live.Piece(1).Storage().WriteAt(tail, 0); n != len(tail) || err != nil {
				t.Fatalf("seed second RAM piece: n=%d err=%v", n, err)
			}
			verify(t, 1)
			reader := cache.NewReader(file)
			defer cache.CloseReader(reader)
			reader.SetBounded(6)
			reader.SetRangeEnd(6)
			if _, err := reader.Seek(1, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			want := data[firstFileSize+1:]
			if name == "matches both pieces" {
				// Pressure must leave the active reader's verified pieces in RAM.
				SamplePieceBudget(1)
				resident := make([]byte, len(want))
				if !cache.ReadVerifiedResident(live, firstFileSize+1, resident) || !bytes.Equal(resident, want) {
					t.Fatal("budget sampling changed verified bytes across the piece boundary")
				}
			}
			reader.Reader = capturedPieceRead{Reader: reader.Reader, read: func(p []byte) (int, error) {
				n := copy(p, want)
				switch name {
				case "evicted":
					piece.mPiece.Release()
				case "repopulated but incomplete":
					piece.mPiece.Release()
					if n, err := piece.WriteAt(tail, 0); n != len(tail) || err != nil {
						t.Fatalf("repopulate RAM piece: n=%d err=%v", n, err)
					}
				case "different copy":
					p[1] ^= 0xff
				}
				return n, nil
			}}
			dst := make([]byte, len(want))
			n, err := reader.ReadVerifiedContext(t.Context(), dst)
			if name == "matches both pieces" {
				if err != nil || n != len(want) || !bytes.Equal(dst, want) {
					t.Fatalf("verified read got %d bytes %q, err=%v, want %q", n, dst, err, want)
				}
			} else if err == nil || n != 0 {
				t.Fatalf("unsafe read got n=%d err=%v, want no bytes and a retryable error", n, err)
			}
		})
	}
}
