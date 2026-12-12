package torr

import (
	"testing"

	"flodni/internal/gostorm/torr/state"
	"github.com/anacrolix/torrent"
)

func TestCachedResidentFileLengthRequiresCanonicalResidentEntry(t *testing.T) {
	stats := []*state.TorrentFileStat{
		{Id: 1, Length: 100},
		nil,
		{Id: 4, Length: 400},
		{Id: 3, Length: 300},
	}
	resident := &Torrent{Torrent: new(torrent.Torrent), Stat: state.TorrentWorking, cachedFileStats: stats}
	for _, tc := range []struct {
		name string
		tr   *Torrent
		id   int
		want int64
		ok   bool
	}{
		{name: "canonical", tr: resident, id: 1, want: 100, ok: true},
		{name: "undefined", tr: resident, id: 0},
		{name: "out of range", tr: resident, id: 5},
		{name: "missing slot", tr: resident, id: 2},
		{name: "noncanonical order", tr: resident, id: 3},
		{name: "closing", tr: &Torrent{Torrent: new(torrent.Torrent), Stat: state.TorrentClosed, cachedFileStats: stats}, id: 1},
		{name: "no live engine", tr: &Torrent{Stat: state.TorrentWorking, cachedFileStats: stats}, id: 1},
		{name: "uncached", tr: &Torrent{Torrent: new(torrent.Torrent), Stat: state.TorrentWorking}, id: 1},
		{name: "absent", id: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.tr.CachedResidentFileLength(tc.id)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("length, ok = %d, %t, want %d, %t", got, ok, tc.want, tc.ok)
			}
		})
	}
}
