package library

import (
	"os"
	"path/filepath"
	"testing"

	"flodni/internal/metadb"
)

func TestTVAddRejectsEscapingStubParent(t *testing.T) {
	tests := []struct {
		name      string
		episode   int
		numbering string
		seasonDir bool
		dangling  bool
	}{
		{name: "single episode fast lookup", episode: 1},
		{name: "legacy pack", seasonDir: true},
		{name: "absolute pack", numbering: "absolute"},
		{name: "dangling show parent", numbering: "absolute", dangling: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newCharEnv(t,
				FileStat{ID: 1, Path: "Series.S01E01.mkv", Length: 1 << 30},
				FileStat{ID: 2, Path: "Series.EP1.mkv", Length: 1 << 30},
			)
			outside := t.TempDir()
			show := filepath.Join(e.tv, "Series (2024)")
			season := filepath.Join(outside, "Season.01")
			link, target := show, outside
			if tc.seasonDir {
				link, target = filepath.Join(show, "Season.01"), season
			}
			if tc.dangling {
				target = filepath.Join(outside, "missing")
			}
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(season, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			stubPath := filepath.Join(season, EpisodeFilename("Series", 1, 1, charPackHash[:8]))
			if tc.episode > 0 {
				// The fast lookup must reject an exact-looking stub outside TVDir.
				if err := WriteStub(stubPath, e.m.streamURL(charPackHash, 1), 1<<30, charPackHash, ""); err != nil {
					t.Fatal(err)
				}
			}
			resp, err := e.add(AddRequest{Type: "tv", Title: "Series", FirstAirDate: "2024",
				Hash: charPackHash, Season: 1, Episode: tc.episode, EpisodeNumbering: tc.numbering})
			if err == nil {
				t.Fatalf("add accepted an escaping parent: %+v", resp)
			}
			if len(e.reg.rows) != 0 || (tc.episode == 0 && exists(stubPath)) || (tc.dangling && exists(target)) {
				t.Fatalf("rejected add changed the outside tree or registry: %v", e.reg.rows)
			}
		})
	}
}

func TestTVAddSupersedesRegistryFromPreviousDirectory(t *testing.T) {
	e := newCharEnv(t, FileStat{ID: 1, Path: "Series.EP1.mkv", Length: 1 << 30})
	oldStub := filepath.Join(t.TempDir(), "Series_S01E01_deadbeef.mkv")
	if err := WriteStub(oldStub, e.m.streamURL(charOtherHash, 1), 1<<30, charOtherHash, ""); err != nil {
		t.Fatal(err)
	}
	key := EpisodeKey("Series", 1, 1)
	e.reg.rows[key] = metadb.EpisodeEntry{EpisodeKey: key, Hash: charOtherHash, FilePath: oldStub}
	req := AddRequest{Type: "tv", Title: "Series", Hash: charPackHash, Season: 1,
		EpisodeNumbering: "absolute", Replace: ReplaceNever}
	resp, err := e.add(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Decision != DecisionAdded || len(resp.Files) != 1 || e.reg.rows[key].FilePath != resp.Files[0].Path ||
		e.eng.reads != 0 || !exists(oldStub) {
		t.Fatalf("moved registry row = %+v, response = %+v, read samples = %d, old stub exists = %v",
			e.reg.rows[key], resp, e.eng.reads, exists(oldStub))
	}
}

func TestReplaceNeverKeepsARegisteredDanglingStubSymlink(t *testing.T) {
	e := newCharEnv(t, FileStat{ID: 1, Path: "Series.EP1.mkv", Length: 1 << 30})
	season := filepath.Join(e.tv, "Series", "Season.01")
	rmMkdir(t, season)
	oldStub := filepath.Join(season, EpisodeFilename("Series", 1, 1, charOtherHash[:8]))
	target := filepath.Join(season, "missing.mkv")
	rmLink(t, target, oldStub)
	key := EpisodeKey("Series", 1, 1)
	prior := metadb.EpisodeEntry{EpisodeKey: key, Hash: charOtherHash, FilePath: oldStub, QualityScore: 5}
	e.reg.rows[key] = prior

	resp, err := e.add(AddRequest{Type: "tv", Title: "Series", Hash: charPackHash, Season: 1,
		EpisodeNumbering: "absolute", Replace: ReplaceNever, QualityScore: 10})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Decision != DecisionKept || len(resp.Skipped) != 1 || len(resp.Files) != 0 || e.eng.reads != 0 {
		t.Fatalf("dangling stub should occupy the episode: response = %+v, read samples = %d", resp, e.eng.reads)
	}
	if got, err := os.Readlink(oldStub); err != nil || got != target {
		t.Fatalf("previous stub link = %q, want %q, err = %v", got, target, err)
	}
	if len(e.reg.rows) != 1 || e.reg.rows[key] != prior {
		t.Fatalf("replace=never changed the registry: %+v", e.reg.rows)
	}
}
