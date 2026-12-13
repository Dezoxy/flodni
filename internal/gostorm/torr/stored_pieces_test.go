package torr

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"io"
	"math"
	"reflect"
	"testing"

	"flodni/internal/gostorm/torr/state"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

func storedPieceFixture() (metainfo.Info, []*state.TorrentFileStat, map[int][]byte) {
	return metainfo.Info{
		Name: "Title", NameUtf8: "Série", PieceLength: 5,
		Files: []metainfo.FileInfo{
			{Length: 6, Path: []string{"E10.mkv"}, PathUtf8: []string{"Épisode10.mkv"}},
			{Length: 2, Path: []string{".pad", "2"}},
			{Length: 0, Path: []string{"Empty"}},
			{Length: 6, Path: []string{"E2.mkv"}, PathUtf8: []string{"Épisode2.mkv"}},
		},
	}, []*state.TorrentFileStat{
		{Id: 1, Path: "Série/.pad/2", Length: 2},
		{Id: 2, Path: "Série/Empty", Length: 0},
		{Id: 3, Path: "Série/Épisode2.mkv", Length: 6},
		{Id: 4, Path: "Série/Épisode10.mkv", Length: 6},
	}, map[int][]byte{1: []byte("xy"), 3: []byte("abcdef"), 4: []byte("ABCDEF")}
}

func storedPieceFixtureInfo(t *testing.T, info metainfo.Info, data []byte) (metainfo.Hash, []byte) {
	t.Helper()
	for off := 0; off < len(data); off += int(info.PieceLength) {
		sum := sha1.Sum(data[off:min(len(data), off+int(info.PieceLength))])
		info.Pieces = append(info.Pieces, sum[:]...)
	}
	raw, err := bencode.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	return sha1.Sum(raw), raw
}

func openStoredPieceFixture(t *testing.T) (*StoredV1File, map[int][]byte) {
	t.Helper()
	info, stored, contents := storedPieceFixture()
	hash, raw := storedPieceFixtureInfo(t, info, []byte("ABCDEFxyabcdef"))
	f, err := newStoredV1File(t.Context(), hash, 3, 6, raw, stored)
	if err != nil {
		t.Fatal(err)
	}
	return f, contents
}

func TestStoredV1PieceReadsAcrossFilesAndFinalPiece(t *testing.T) {
	f, contents := openStoredPieceFixture(t)
	first, last, size, ok := f.PieceRange(0, 6)
	if !ok || first != 1 || last != 2 || size != 9 || f.PieceBytes(2) != 4 || f.PieceBytes(3) != 0 {
		t.Fatalf("piece range: first=%d last=%d size=%d ok=%v", first, last, size, ok)
	}
	if _, _, _, ok := f.PieceRange(0, math.MaxInt64); ok {
		t.Fatal("accepted out-of-bounds range")
	}
	type span struct {
		id        int
		off, size int64
	}
	var calls []span
	read := func(_ context.Context, id int, size, off int64, dst []byte) (int, error) {
		calls = append(calls, span{id, off, int64(len(dst))})
		src := contents[id]
		if size != int64(len(src)) || off < 0 || off+int64(len(dst)) > size {
			t.Fatalf("read for file %d has size=%d off=%d len=%d", id, size, off, len(dst))
		}
		return copy(dst, src[off:]), nil
	}
	out := make([]byte, 6)
	n, err := f.ReadAtVerified(t.Context(), out, 0, read)
	want := []span{{4, 5, 1}, {1, 0, 2}, {3, 0, 2}, {3, 2, 4}}
	if n != 6 || err != nil || string(out) != "abcdef" || !reflect.DeepEqual(calls, want) {
		t.Fatalf("n=%d err=%v data=%q calls=%v", n, err, out, calls)
	}
	contents[3][2] = 'X'
	n, err = f.ReadAtVerified(t.Context(), out[:1], 2, read)
	if n != 1 || err != nil || out[0] != 'c' || len(calls) != len(want) {
		t.Fatalf("verified copy reused after SSD change: %d %v %q calls=%v", n, err, out[:1], calls)
	}
}

func TestStoredV1PieceRejectsIncompleteOrTamperedData(t *testing.T) {
	for _, name := range []string{"missing neighboring span", "short local read", "tampered padding", "tampered target"} {
		t.Run(name, func(t *testing.T) {
			f, contents := openStoredPieceFixture(t)
			calls := 0
			read := func(_ context.Context, id int, _, off int64, dst []byte) (int, error) {
				calls++
				if id == 4 && name == "missing neighboring span" {
					return 0, io.EOF
				}
				if id == 1 && name == "short local read" {
					return copy(dst[:1], contents[id][off:]), nil
				}
				n := copy(dst, contents[id][off:])
				if id == 1 && name == "tampered padding" || id == 3 && name == "tampered target" {
					clear(dst)
				}
				return n, nil
			}
			out := bytes.Repeat([]byte{0x5a}, 2)
			if n, err := f.ReadAtVerified(t.Context(), out, 0, read); n != 0 || !errors.Is(err, ErrStoredPieceUnavailable) || string(out) != "ZZ" {
				t.Fatalf("unverified output: %d %v %q", n, err, out)
			}
			before := calls
			if n, err := f.ReadAtVerified(t.Context(), out, 0, read); n != 0 || !errors.Is(err, ErrStoredPieceUnavailable) || calls != before {
				t.Fatalf("replayed the local miss: %d %v calls=%d want %d", n, err, calls, before)
			}
		})
	}
}

func TestStoredV1PieceRejectsAmbiguousOrStaleIdentity(t *testing.T) {
	for _, name := range []string{"wrong hash", "wrong size", "twice same ID", "swapped equal lengths", "duplicate path", "comparator tie", "v2", "unsafe path", "length overflow", "piece count", "oversize piece"} {
		t.Run(name, func(t *testing.T) {
			info, stored, _ := storedPieceFixture()
			size := int64(6)
			switch name {
			case "wrong size":
				size++
			case "twice same ID":
				stored[3].Id = stored[2].Id
			case "swapped equal lengths":
				stored[3].Path, stored[2].Path = stored[2].Path, stored[3].Path
			case "duplicate path":
				info.Files[0].PathUtf8 = info.Files[3].PathUtf8
				stored[3].Path = stored[2].Path
			case "comparator tie":
				info.Files[0].PathUtf8 = []string{"Épisode2.a.mkv"}
				stored[3].Path = "Série/Épisode2.a.mkv"
				info.Files[3].PathUtf8 = []string{"Épisode02.mkv"}
				stored[2].Path = "Série/Épisode02.mkv"
			case "v2":
				info.MetaVersion = 2
			case "unsafe path":
				info.Files[1].Path[0] = ".."
				stored[0].Path = "Série/../2"
			case "length overflow":
				info.Files[0].Length = math.MaxInt64
			case "piece count":
				info.Files[0].Length += info.PieceLength
			case "oversize piece":
				info.PieceLength = storedMaxPieceBytes + 1
			}
			hash, raw := storedPieceFixtureInfo(t, info, []byte("ABCDEFxyabcdef"))
			if name == "wrong hash" {
				hash[0] ^= 1
			}
			if _, err := newStoredV1File(t.Context(), hash, 3, size, raw, stored); !errors.Is(err, ErrStoredPieceUnavailable) {
				t.Fatalf("accepted unsafe layout, err=%v", err)
			}
		})
	}
}

func TestStoredV1PieceSingleFileCancellationAndBudget(t *testing.T) {
	data := bytes.Repeat([]byte("x"), storedVerifyMaxPieces+2)
	info := metainfo.Info{Name: "plain.mkv", NameUtf8: "épisode.mkv", PieceLength: 1, Length: int64(len(data))}
	hash, raw := storedPieceFixtureInfo(t, info, data)
	stored := []*state.TorrentFileStat{{Id: 1, Path: "épisode.mkv", Length: int64(len(data))}}
	f, err := newStoredV1File(t.Context(), hash, 1, int64(len(data)), raw, stored)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	out := make([]byte, 1)
	n, err := f.ReadAtVerified(ctx, out, 0, func(_ context.Context, _ int, _, _ int64, dst []byte) (int, error) {
		cancel()
		return copy(dst, data), nil
	})
	if n != 0 || !errors.Is(err, context.Canceled) || out[0] != 0 {
		t.Fatalf("canceled read: n=%d err=%v data=%q", n, err, out)
	}
	read := func(_ context.Context, _ int, _, off int64, dst []byte) (int, error) {
		return copy(dst, data[off:]), nil
	}
	for i := 0; i < storedVerifyMaxPieces-1; i++ {
		if n, err := f.ReadAtVerified(t.Context(), out, int64(i), read); n != 1 || err != nil || out[0] != 'x' {
			t.Fatalf("piece %d: n=%d err=%v data=%q", i, n, err, out)
		}
	}
	if n, err := f.ReadAtVerified(t.Context(), out, storedVerifyMaxPieces-1, read); n != 0 || !errors.Is(err, ErrStoredPieceUnavailable) {
		t.Fatalf("exhausted verifier read %d bytes: %v", n, err)
	}
	if n, err := f.ReadAtVerified(t.Context(), out, storedVerifyMaxPieces-2, read); n != 1 || err != nil {
		t.Fatalf("already verified piece after limit: n=%d err=%v", n, err)
	}
}

func TestStoredV1PieceDecodersEnforceFileCountBeforeLayout(t *testing.T) {
	for _, count := range []int{storedMaxFiles, storedMaxFiles + 1} {
		raw, err := bencode.Marshal(metainfo.Info{
			Name: "test", Files: make([]metainfo.FileInfo, count),
		})
		if err != nil {
			t.Fatal(err)
		}
		decoded, infoErr := decodeStoredV1Info(t.Context(), raw)
		list := `{"GoStorm":{"Files":[` + string(bytes.Repeat([]byte("{}, "), count-1)) + `{}]}}`
		stat, statErr := decodeStoredPieceIDs(t.Context(), list)
		if count == storedMaxFiles {
			if infoErr != nil || len(decoded.Files) != count || statErr != nil || len(stat) != count {
				t.Fatalf("limit-sized lists: bencode=%d %v json=%d %v", len(decoded.Files), infoErr, len(stat), statErr)
			}
		} else if !errors.Is(infoErr, ErrStoredPieceUnavailable) || !errors.Is(statErr, ErrStoredPieceUnavailable) {
			t.Fatalf("accepted oversized lists: bencode=%v json=%v", infoErr, statErr)
		}
	}
}
