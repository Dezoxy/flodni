package main

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/anacrolix/torrent/storage"
)

func TestRepairStorage(t *testing.T) {
	dir := t.TempDir()
	info := metainfo.Info{Name: "sample.mkv", PieceLength: pieceSize, Length: 2 * pieceSize}
	path := filepath.Join(dir, info.Name)
	if err := writeRandom(path, 93, info.Length, nil); err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	base := storage.NewFileWithCompletion(dir, storage.NewMapPieceCompletion())
	defer func() { _ = base.Close() }()
	s := &repairStorage{ClientImpl: base}
	tr, err := s.OpenTorrent(&info, metainfo.Hash{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	for _, armed := range []bool{false, true} {
		s.armed.Store(armed)
		for _, tc := range []struct{ piece, off int }{{0, 0}, {0, 1}, {1, 0}} {
			buf := make([]byte, 4096)
			if _, err := tr.Piece(info.Piece(tc.piece)).ReadAt(buf, int64(tc.off)); err != nil {
				t.Fatal(err)
			}
			if armed && tc.piece == 0 && tc.off == 0 {
				buf[0] ^= 1
			}
			start := tc.piece*pieceSize + tc.off
			if !bytes.Equal(buf, want[start:start+len(buf)]) {
				t.Fatalf("wrong bytes armed=%t piece=%d offset=%d", armed, tc.piece, tc.off)
			}
		}
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatal("local fixture changed")
	}
}

func TestRepairTracker(t *testing.T) {
	core, bad := net.IPv4(192, 0, 2, 1).To4(), net.IPv4(192, 0, 2, 2).To4()
	hash := metainfo.Hash{1, 2, 3}
	tracker := repairTracker(core, bad, 51413, hash)
	call := func(remote, hash, port string, want net.IP, wantPort int) {
		t.Helper()
		q := url.Values{"port": {port}, "info_hash": {hash}}
		r := httptest.NewRequest("GET", "/announce?"+q.Encode(), nil)
		r.RemoteAddr = remote + ":5678"
		w := httptest.NewRecorder()
		tracker.ServeHTTP(w, r)
		var result struct {
			Peers string `bencode:"peers"`
		}
		if err := bencode.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		peers := []byte(result.Peers)
		if want == nil {
			if len(peers) != 0 {
				t.Fatal("unexpected tracker peer")
			}
			return
		}
		if len(peers) != 6 || !want.Equal(net.IP(peers[:4])) || int(binary.BigEndian.Uint16(peers[4:])) != wantPort {
			t.Fatal("wrong tracker peer")
		}
	}
	const good = "192.0.2.3"
	call(core.String(), "unknown", "4444", nil, 0)
	call(core.String(), string(hash[:]), "65536", nil, 0)
	call(good, string(hash[:]), "51413", nil, 0)
	call(core.String(), string(hash[:]), "5555", bad, 51413)
	call(good, "unknown", "51413", nil, 0)
	call(good, string(hash[:]), "51413", core, 5555)
}

func TestRepairReferences(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.mkv")
	if err := writeRandom(path, 93, 4<<20+12345, nil); err != nil {
		t.Fatal(err)
	}
	mi, err := buildMetaInfo(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil || info.Private == nil || !*info.Private || mi.Announce != announce {
		t.Fatal("repair fixture must be private")
	}
	if err := repairReferences(dir, path, mi.HashInfoBytes()); err != nil {
		t.Fatal(err)
	}
	read := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	head := read("sample.mkv")[:4<<20]
	if !bytes.Equal(head, read("original")) || string(read("hash")) != mi.HashInfoBytes().HexString() {
		t.Fatal("reference differs from fixture")
	}
	head[4096] ^= 1
	if !bytes.Equal(head, read("modified")) {
		t.Fatal("disk observation must change one byte and preserve size")
	}
}

func TestRepairReseedTracker(t *testing.T) {
	out := t.TempDir()
	hash := metainfo.Hash{1, 2, 3}
	ip := net.IPv4(192, 0, 2, 3).To4()
	for _, marker := range []string{"wrong", hash.HexString()} {
		if err := writeAtomic(filepath.Join(out, "hash"), marker); err != nil {
			t.Fatal(err)
		}
		h, err := reseedTracker(out, ip, 51413, hash)
		if marker != hash.HexString() {
			if err == nil || h != nil {
				t.Fatal("started tracker for a different fixture")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, fixture := range []string{"wrong", string(hash[:])} {
			r := httptest.NewRequest("GET", "/announce?info_hash="+url.QueryEscape(fixture), nil)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var result struct {
				Peers string `bencode:"peers"`
			}
			if err := bencode.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			peers := []byte(result.Peers)
			if fixture == "wrong" {
				if len(peers) != 0 {
					t.Fatal("tracker exposed source for another torrent")
				}
			} else if len(peers) != 6 || !ip.Equal(net.IP(peers[:4])) || binary.BigEndian.Uint16(peers[4:]) != 51413 {
				t.Fatal("wrong recovery peer")
			}
		}
	}
}
