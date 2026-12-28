package library

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"flodni/internal/metadb"
)

func legacyPackFile(t *testing.T, e *charEnv, ep int, file FileStat, hash string) AddedFile {
	t.Helper()
	path := filepath.Join(e.tv, "Show", "Season.01", EpisodeFilename("Show", 1, ep, hash[:8]))
	if err := WriteStub(path, e.m.streamURL(hash, file.ID), file.Length, hash, ""); err != nil {
		t.Fatal(err)
	}
	key := EpisodeKey("Show", 1, ep)
	e.reg.rows[key] = metadb.EpisodeEntry{EpisodeKey: key, Hash: hash, FilePath: path, Source: "api", QualityScore: 5, Created: 1000}
	return AddedFile{Path: path, FusePath: e.m.fusePath(path), FileIndex: file.ID, Size: file.Length, Season: 1, Episode: ep}
}

func TestLegacyPackAlreadyPresent(t *testing.T) {
	old := FileStat{ID: 2, Path: "pack/Season 0/101.mkv", Length: 100 << 20}
	good := FileStat{ID: 1, Path: "pack/Show.S01E01.mkv", Length: 20 << 20}
	for _, tc := range []struct {
		name          string
		mixed         bool
		replace, warm string
		cold          bool
	}{
		{"mixed", true, "", "", false},
		{"never", true, ReplaceNever, "", false},
		{"only conflicts", false, "", "", false},
		{"only conflicts never", false, ReplaceNever, "", false},
		{"normal", true, "", WarmNormal, false},
		{"cold", true, ReplaceNever, WarmCold, true},
		{"inherited cold", false, "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newCharEnv(t, old, FileStat{ID: 3, Path: "pack/Season.02/show101.mkv", Length: old.Length})
			if tc.mixed {
				e.eng.files = append(e.eng.files, good)
			}
			f := legacyPackFile(t, e, 1, old, charPackHash)
			key := EpisodeKey("Show", 1, 1)
			row := e.reg.rows[key]
			reg := &gapRegistry{memRegistry: e.reg}
			e.m.cfg.Registry = reg
			p := &WarmPolicies{cold: make(map[string]*coldRelease)}
			e.m.cfg.WarmPolicies = p
			if tc.cold {
				p.cold[charPackHash] = newColdRelease()
				p.recordFiles(charPackHash, []AddedFile{f})
			}
			e.m.cfg.OnAdded = func(string, []AddedFile) { t.Error("announced an existing episode") }
			before := readFile(t, f.Path)
			info, err := os.Stat(f.Path)
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, Replace: tc.replace, WarmPolicy: tc.warm})
			if err != nil {
				t.Fatal(err)
			}
			rec := libraryRequest(t, NewHandler(e.m).Add, http.MethodPost, "/api/library/add", string(b), http.StatusOK)
			var got AddResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			decision := ""
			if tc.replace != "" {
				decision = DecisionAlreadyPresent
			}
			if !got.AlreadyPresent || got.Decision != decision || !reflect.DeepEqual(got.Files, []AddedFile{f}) {
				t.Fatalf("re-add = %+v, want the old episode already present", got)
			}
			after, err := os.Stat(f.Path)
			if err != nil || !os.SameFile(info, after) || readFile(t, f.Path) != before || e.reg.rows[key] != row || len(reg.cleared) != 0 {
				t.Fatalf("changed stub, row or gaps, stat error = %v", err)
			}
			if e.eng.reads != 0 || len(e.eng.removed) != 0 || tc.cold && (p.ColdFiles() != 1 || p.cold[charPackHash].paths[f.Path] != old.ID) {
				t.Fatal("read, dropped or reindexed a preserved file")
			}
		})
	}
}

func TestLegacyPackLineStubAndWarmPolicy(t *testing.T) {
	old := FileStat{ID: 2, Path: "Season 0/101.mkv", Length: 5 << 20}
	e := newCharEnv(t, old)
	f := legacyPackFile(t, e, 1, old, charOtherHash)
	upper := strings.ToUpper(charOtherHash)
	before := fmt.Sprintf("https://engine/stream?index=2&link=%s&play\n%d\n", upper, old.Length)
	if err := os.WriteFile(f.Path, []byte(before), 0600); err != nil {
		t.Fatal(err)
	}
	key := EpisodeKey("Show", 1, 1)
	row := e.reg.rows[key]
	row.Hash = upper
	e.reg.rows[key] = row
	e.m.cfg.WarmPolicies = &WarmPolicies{cold: make(map[string]*coldRelease)}
	req := AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charOtherHash, WarmPolicy: WarmCold}
	if _, err := e.add(req); statusOf(t, err) != http.StatusConflict {
		t.Fatalf("warm policy change got %v, want 409", err)
	}
	req.WarmPolicy = WarmNormal
	resp, err := e.add(req)
	if err != nil || !resp.AlreadyPresent || !reflect.DeepEqual(resp.Files, []AddedFile{f}) {
		t.Fatalf("line stub retry = %+v, error = %v", resp, err)
	}
	if readFile(t, f.Path) != before || e.reg.rows[key] != row {
		t.Fatal("line stub or registry was rewritten")
	}
}

func TestLegacyPackEarlierLabelWins(t *testing.T) {
	old := FileStat{ID: 2, Path: "Season 0/101.mkv", Length: 100 << 20}
	good := FileStat{ID: 1, Path: "Show.S01E01.mkv", Length: old.Length}
	e := newCharEnv(t, good, old)
	legacyPackFile(t, e, 1, old, charPackHash)
	req := AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash}
	resp, err := e.add(req)
	if err != nil || resp.AlreadyPresent || len(resp.Files) != 1 || resp.Files[0].FileIndex != good.ID {
		t.Fatalf("the earlier file won the original tie, response = %+v, error = %v", resp, err)
	}
}

func TestLegacyPackOtherEpisodes(t *testing.T) {
	old := FileStat{ID: 2, Path: "Season 0/101.mkv", Length: 100 << 20}
	good := FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20}
	for _, mode := range []string{"unchanged", "new", "replace", "refuse"} {
		t.Run(mode, func(t *testing.T) {
			e := newCharEnv(t, old, good)
			first := legacyPackFile(t, e, 1, old, charPackHash)
			req := AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, Replace: ReplaceAlways}
			if mode == "unchanged" {
				legacyPackFile(t, e, 2, good, charPackHash)
			}
			if mode == "replace" || mode == "refuse" {
				legacyPackFile(t, e, 2, good, charOtherHash)
			}
			if mode == "refuse" {
				req.Replace = ReplaceNever
			}
			key := EpisodeKey("Show", 1, 1)
			second := EpisodeKey("Show", 1, 2)
			one, two := e.reg.rows[key], e.reg.rows[second]
			reg := &gapRegistry{memRegistry: e.reg}
			e.m.cfg.Registry = reg
			var announced []AddedFile
			e.m.cfg.OnAdded = func(_ string, files []AddedFile) { announced = append(announced, files...) }
			resp, err := e.add(req)
			if err != nil {
				t.Fatal(err)
			}
			if len(resp.Files) == 0 || resp.Files[0] != first || e.reg.rows[key] != one {
				t.Fatalf("missing preserved episode: %+v", resp)
			}
			if mode == "unchanged" || mode == "refuse" {
				if !resp.AlreadyPresent || resp.Decision != DecisionAlreadyPresent || len(announced) > 0 || len(reg.cleared) > 0 || e.reg.rows[second] != two || e.eng.reads != 0 {
					t.Fatalf("unexpected writes or response: %+v", resp)
				}
				if mode == "refuse" && (len(resp.Files) != 1 || len(resp.Skipped) != 1) || mode == "unchanged" && len(resp.Files) != 2 {
					t.Fatalf("wrong file list: %+v", resp)
				}
				return
			}
			if resp.AlreadyPresent || len(resp.Files) != 2 || resp.Files[1].FileIndex != good.ID || !reflect.DeepEqual(announced, resp.Files[1:]) || !reflect.DeepEqual(reg.cleared, []string{second}) {
				t.Fatalf("response = %+v, announced = %+v, gaps = %v", resp, announced, reg.cleared)
			}
			if mode == "replace" && (!reflect.DeepEqual(e.eng.readIDs, []int{good.ID}) || !reflect.DeepEqual(e.eng.removed, []string{charOtherHash})) {
				t.Fatalf("sampled %v, removed %v", e.eng.readIDs, e.eng.removed)
			}
		})
	}
}

func TestLegacyPackRequiresOriginalWinner(t *testing.T) {
	old := FileStat{ID: 2, Path: "Season.00/101.mkv", Length: 100 << 20}
	for _, tc := range []string{
		"fresh", "missing stub", "missing row", "wrong key", "wrong path",
		"foreign row", "foreign stub", "wrong index", "wrong size", "imdb",
		"corrupt", "larger winner", "earlier tie", "symlink", "zero index",
		"zero size", "ambiguous index", "extended hash", "missing hostname",
	} {
		t.Run(tc, func(t *testing.T) {
			e := newCharEnv(t, old)
			req := AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash}
			if tc != "fresh" {
				if tc == "zero index" {
					e.eng.files[0].ID = 0
				}
				if tc == "zero size" {
					e.eng.files[0].Length = 0
				}
				f := legacyPackFile(t, e, 1, e.eng.files[0], charPackHash)
				key := EpisodeKey("Show", 1, 1)
				row := e.reg.rows[key]
				foreign := charPackHash[:8] + strings.Repeat("a", 32)
				switch tc {
				case "missing stub":
					if err := os.Remove(f.Path); err != nil {
						t.Fatal(err)
					}
				case "missing row":
					delete(e.reg.rows, key)
				case "wrong key":
					row.EpisodeKey = EpisodeKey("Show", 1, 2)
					e.reg.rows[key] = row
				case "wrong path":
					row.FilePath += ".other"
					e.reg.rows[key] = row
				case "foreign row":
					row.Hash = foreign
					e.reg.rows[key] = row
				case "foreign stub":
					legacyPackFile(t, e, 1, old, foreign)
					e.reg.rows[key] = row
				case "wrong index", "wrong size", "imdb":
					imdb := ""
					if tc == "imdb" {
						imdb = "tt1234567"
					} else if tc == "wrong index" {
						f.FileIndex++
					} else {
						f.Size++
					}
					if err := WriteStub(f.Path, e.m.streamURL(req.Hash, f.FileIndex), f.Size, req.Hash, imdb); err != nil {
						t.Fatal(err)
					}
				case "ambiguous index", "extended hash", "missing hostname":
					stream := e.m.streamURL(req.Hash, old.ID) + "&index=3"
					if tc == "extended hash" {
						stream = e.m.streamURL(req.Hash+"a", old.ID)
					} else if tc == "missing hostname" {
						stream = strings.Replace(e.m.streamURL(req.Hash, old.ID), "engine", ":80", 1)
					}
					if err := WriteStub(f.Path, stream, f.Size, req.Hash, ""); err != nil {
						t.Fatal(err)
					}
				case "corrupt":
					if err := os.WriteFile(f.Path, []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				case "larger winner", "earlier tie":
					other := FileStat{ID: 3, Path: "Season 2/show101.mkv", Length: old.Length}
					if tc == "larger winner" {
						other.Length++
					}
					e.eng.files = []FileStat{other, old}
				case "symlink":
					if err := os.Rename(f.Path, f.Path+".real"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(f.Path+".real", f.Path); err != nil {
						t.Fatal(err)
					}
				}
			}
			_, err := e.add(req)
			if statusOf(t, err) != http.StatusUnprocessableEntity {
				t.Fatalf("got %v, want 422", err)
			}
			if tc == "fresh" && (len(mkvs(t, e.tv)) != 0 || len(e.reg.rows) != 0 || !reflect.DeepEqual(e.eng.removed, []string{req.Hash})) {
				t.Fatal("fresh pack left state")
			}
		})
	}
}

type changingPackRegistry struct {
	*memRegistry
	reads  int
	change func()
}

func (r *changingPackRegistry) GetEpisode(key string) (*metadb.EpisodeEntry, bool, error) {
	if key == EpisodeKey("Show", 1, 2) {
		r.reads++
		if r.reads == 2 {
			r.change()
		}
	}
	return r.memRegistry.GetEpisode(key)
}

func TestLegacyPackRechecksBeforeWriting(t *testing.T) {
	for _, change := range []string{"stub", "row", "reappearing stub"} {
		t.Run(change, func(t *testing.T) {
			old := FileStat{ID: 2, Path: "Season 0/102.mkv", Length: 100 << 20}
			e := newCharEnv(t, FileStat{ID: 1, Path: "Show.S01E01.mkv", Length: 20 << 20}, old)
			f := legacyPackFile(t, e, 2, old, charPackHash)
			key := EpisodeKey("Show", 1, 2)
			if change == "reappearing stub" {
				e.eng.files = append(e.eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20})
				if err := os.Rename(f.Path, f.Path+".away"); err != nil {
					t.Fatal(err)
				}
			}
			e.m.cfg.Registry = &changingPackRegistry{memRegistry: e.reg, change: func() {
				switch change {
				case "row":
					delete(e.reg.rows, key)
				case "stub":
					if err := WriteStub(f.Path, e.m.streamURL(charPackHash, 3), f.Size, charPackHash, ""); err != nil {
						t.Fatal(err)
					}
				case "reappearing stub":
					if err := os.Rename(f.Path+".away", f.Path); err != nil {
						t.Fatal(err)
					}
				}
			}}
			_, err := e.add(AddRequest{Type: "tv", Title: "Show", Hash: charPackHash, Season: 1})
			if statusOf(t, err) != http.StatusConflict {
				t.Fatalf("got %v, want 409", err)
			}
			if len(mkvs(t, e.tv)) != 1 || e.reg.rows[EpisodeKey("Show", 1, 1)].Hash != "" {
				t.Fatal("new episode was not rolled back")
			}
			if change == "row" && e.reg.rows[key].Hash != "" ||
				change == "stub" && readStubOnly(f.Path).FileIndex != 3 ||
				change == "reappearing stub" && readStubOnly(f.Path).FileIndex != old.ID {
				t.Fatal("external change was undone")
			}
		})
	}
}

func TestLegacyPackStaleRow(t *testing.T) {
	for _, tc := range []struct {
		name, policy, alias string
		score               int
		reverse, refused    bool
	}{
		{name: "default"},
		{name: "always foreign", policy: ReplaceAlways, alias: "foreign"},
		{name: "normalized", policy: ReplaceAlways, alias: "normalized", reverse: true},
		{name: "parent symlink", policy: ReplaceIfBetter, score: 6, alias: "symlink"},
		{name: "never", policy: ReplaceNever, score: 6, refused: true},
		{name: "equal score", policy: ReplaceIfBetter, score: 5, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept, fresh := 1, 2
			if tc.reverse {
				kept, fresh = fresh, kept
			}
			old := FileStat{ID: 2, Path: fmt.Sprintf("Season 0/1%02d.mkv", kept), Length: 100 << 20}
			good := FileStat{ID: 3, Path: fmt.Sprintf("Show.S01E%02d.mkv", fresh), Length: 20 << 20}
			e := newCharEnv(t, old, good)
			f := legacyPackFile(t, e, kept, old, charPackHash)
			key := EpisodeKey("Show", 1, kept)
			original := e.reg.rows[key]
			stale := original
			stale.EpisodeKey = EpisodeKey("Show", 1, fresh)
			switch tc.alias {
			case "foreign":
				stale.Hash = charOtherHash
			case "normalized":
				stale.FilePath = filepath.Dir(f.Path) + "/./" + filepath.Base(f.Path)
			case "symlink":
				if err := os.Symlink("Season.01", filepath.Join(e.tv, "Show", "alias")); err != nil {
					t.Fatal(err)
				}
				stale.FilePath = filepath.Join(e.tv, "Show", "alias", filepath.Base(f.Path))
			}
			e.reg.rows[stale.EpisodeKey] = stale
			p := &WarmPolicies{cold: map[string]*coldRelease{charPackHash: newColdRelease()}}
			p.recordFiles(charPackHash, []AddedFile{f})
			e.m.cfg.WarmPolicies = p
			var announced []AddedFile
			e.m.cfg.OnAdded = func(_ string, files []AddedFile) { announced = append(announced, files...) }
			resp, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, Replace: tc.policy, QualityScore: tc.score})
			if err != nil {
				t.Fatal(err)
			}
			if readStubOnly(f.Path).FileIndex != old.ID || e.reg.rows[key] != original || p.cold[charPackHash].paths[f.Path] != old.ID || len(resp.Replaced) != 0 || len(e.eng.removed) != 0 {
				t.Fatalf("protected episode lost, replaced = %v, removals = %v", resp.Replaced, e.eng.removed)
			}
			if tc.refused {
				if !resp.AlreadyPresent || len(resp.Skipped) != 1 || e.reg.rows[stale.EpisodeKey] != stale || len(announced) != 0 || e.eng.reads != 0 {
					t.Fatalf("refusal = %+v", resp)
				}
				return
			}
			if len(resp.Files) != 2 || resp.Files[kept-1] != f || len(announced) != 1 || announced[0] != resp.Files[fresh-1] || announced[0].FileIndex != good.ID || e.reg.rows[stale.EpisodeKey].FilePath != announced[0].Path || !reflect.DeepEqual(e.eng.readIDs, []int{good.ID}) {
				t.Fatalf("response = %+v, announcements = %+v, sampled = %v", resp, announced, e.eng.readIDs)
			}
		})
	}
}

func TestLegacyPackStaleRowRollback(t *testing.T) {
	old := FileStat{ID: 2, Path: "Season 0/101.mkv", Length: 100 << 20}
	e := newCharEnv(t, old, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20}, FileStat{ID: 4, Path: "Show.S01E03.mkv", Length: 20 << 20})
	f := legacyPackFile(t, e, 1, old, charPackHash)
	stale := metadb.EpisodeEntry{EpisodeKey: EpisodeKey("Show", 1, 2), Hash: charOtherHash, FilePath: f.Path, Created: 1000}
	e.reg.rows[stale.EpisodeKey] = stale
	bad := filepath.Join(filepath.Dir(f.Path), EpisodeFilename("Show", 1, 3, charPackHash[:8]))
	if err := os.Mkdir(bad, 0700); err != nil {
		t.Fatal(err)
	}
	_, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash})
	if statusOf(t, err) != http.StatusInternalServerError || e.reg.rows[stale.EpisodeKey] != stale || len(mkvs(t, e.tv)) != 1 || readStubOnly(f.Path).FileIndex != old.ID {
		t.Fatalf("rollback failed, error = %v, rows = %+v", err, e.reg.rows)
	}
}

func TestLegacyPackRepairsSibling(t *testing.T) {
	old := FileStat{ID: 2, Path: "Season 0/101.mkv", Length: 100 << 20}
	good := FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20}
	e := newCharEnv(t, old, good)
	f := legacyPackFile(t, e, 1, old, charPackHash)
	sibling := legacyPackFile(t, e, 2, good, charPackHash)
	bad := fmt.Sprintf("broken?link=%s&index=%d", charPackHash, good.ID)
	if err := WriteStub(sibling.Path, bad, sibling.Size, charPackHash, ""); err != nil {
		t.Fatal(err)
	}
	var announced []AddedFile
	e.m.cfg.OnAdded = func(_ string, files []AddedFile) { announced = append(announced, files...) }
	resp, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash})
	if err != nil {
		t.Fatal(err)
	}
	_, raw, err := readStubURL(sibling.Path)
	if err != nil || raw != e.m.streamURL(charPackHash, good.ID) || resp.AlreadyPresent || !reflect.DeepEqual(announced, []AddedFile{sibling}) || readStubOnly(f.Path).FileIndex != old.ID {
		t.Fatalf("bad sibling repair, error = %v, already present = %t, announcements = %+v", err, resp.AlreadyPresent, announced)
	}
}

func TestLegacyPackOutputCleanup(t *testing.T) {
	for _, tc := range []struct {
		name          string
		target, stale int
		existing      bool
	}{
		{"intact sibling", 2, 3, true},
		{"new sibling later", 3, 2, false},
		{"new sibling earlier", 2, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}
			e := newCharEnv(t, old, FileStat{ID: 2, Path: "Show.S01E02.mkv", Length: 20 << 20}, FileStat{ID: 3, Path: "Show.S01E03.mkv", Length: 20 << 20})
			first := legacyPackFile(t, e, 1, old, charPackHash)
			if tc.existing {
				legacyPackFile(t, e, tc.target, e.eng.files[tc.target-1], charPackHash)
			}
			key := EpisodeKey("Show", 1, tc.stale)
			target := filepath.Join(filepath.Dir(first.Path), EpisodeFilename("Show", 1, tc.target, charPackHash[:8]))
			e.reg.rows[key] = metadb.EpisodeEntry{EpisodeKey: key, Hash: charOtherHash, FilePath: target}
			resp, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, Replace: ReplaceAlways})
			if err != nil || len(resp.Files) != 3 {
				t.Fatalf("response = %+v, error = %v", resp, err)
			}
			for _, f := range resp.Files {
				if readStubOnly(f.Path).FileIndex != f.FileIndex {
					t.Errorf("returned missing episode %d", f.Episode)
				}
			}
			if len(resp.Replaced) > 0 || len(e.eng.removed) > 0 {
				t.Fatal("counted an output as a replaced release")
			}
		})
	}
}

type packCleanupRegistry struct {
	*memRegistry
	change func()
	fail   bool
}

func (r *packCleanupRegistry) ClearEpisodeGap(string) error {
	r.change()
	return nil
}

func (r *packCleanupRegistry) UpsertEpisode(key string, row metadb.EpisodeEntry) error {
	if r.fail {
		r.fail = false
		r.change()
		return fmt.Errorf("injected registration failure")
	}
	return r.memRegistry.UpsertEpisode(key, row)
}

func TestLegacyPackParentAlias(t *testing.T) {
	for _, tc := range []struct {
		name                string
		rollback, unrelated bool
	}{
		{"detached cleanup", false, false},
		{"detached rollback", true, false},
		{"unrelated replacement", false, true},
		{"unrelated removal before rollback", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}
			good := FileStat{ID: 2, Path: "Show.S01E02.mkv", Length: 20 << 20}
			e := newCharEnv(t, old, good)
			f := legacyPackFile(t, e, 1, old, charPackHash)
			if tc.rollback {
				legacyPackFile(t, e, 2, good, charPackHash)
			}
			season := filepath.Dir(f.Path)
			real := filepath.Join(filepath.Dir(season), "real")
			if err := os.Rename(season, real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real", season); err != nil {
				t.Fatal(err)
			}
			physical := filepath.Join(real, filepath.Base(f.Path))
			stale := metadb.EpisodeEntry{EpisodeKey: EpisodeKey("Show", 1, 2), FilePath: physical, Hash: charOtherHash, Created: 1000, QualityScore: 7}
			if tc.unrelated {
				stale.FilePath = filepath.Join(e.tv, "other", filepath.Base(f.Path))
				if err := WriteStub(stale.FilePath, e.m.streamURL(charOtherHash, 5), good.Length, charOtherHash, ""); err != nil {
					t.Fatal(err)
				}
			}
			e.reg.rows[stale.EpisodeKey] = stale
			e.m.cfg.Registry = &packCleanupRegistry{memRegistry: e.reg, fail: tc.rollback, change: func() {
				path := season
				if tc.unrelated {
					if !tc.rollback {
						return
					}
					path = stale.FilePath
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}}
			resp, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, Replace: ReplaceAlways})
			if readStubOnly(physical).FileIndex != old.ID {
				t.Error("removed the verified file through another path")
			}
			if tc.rollback {
				if statusOf(t, err) != http.StatusInternalServerError {
					t.Fatalf("error = %v", err)
				}
				row, ok := e.reg.rows[stale.EpisodeKey]
				if tc.unrelated && ok || !tc.unrelated && row != stale {
					t.Fatalf("rollback restored the wrong state: %+v", row)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.unrelated {
				if exists(stale.FilePath) || len(resp.Replaced) != 1 || !reflect.DeepEqual(e.eng.removed, []string{charOtherHash}) {
					t.Fatal("unrelated release was not replaced")
				}
			} else if len(resp.Replaced) != 0 || len(e.eng.removed) != 0 {
				t.Fatal("detached alias treated as an old release")
			}
		})
	}
}

func TestLegacyPackMalformedMetadata(t *testing.T) {
	for _, format := range []string{"object magnet", "blank line"} {
		for _, mode := range []string{"only conflicts", "mixed", "sibling"} {
			t.Run(format+"/"+mode, func(t *testing.T) {
				old := FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}
				good := FileStat{ID: 2, Path: "Show.S01E01.mkv", Length: 5 << 20}
				e := newCharEnv(t, old)
				f := legacyPackFile(t, e, 1, old, charPackHash)
				if mode == "sibling" {
					good.Path = "Show.S01E02.mkv"
					f = legacyPackFile(t, e, 2, good, charPackHash)
				}
				if mode != "only conflicts" {
					e.eng.files = append(e.eng.files, good)
				}
				url := e.m.streamURL(charPackHash, f.FileIndex)
				data := fmt.Sprintf(`{"url":%q,"size":%d,"magnet":{}}`, url, f.Size)
				if format == "blank line" {
					data = fmt.Sprintf("\n%s\n%d\n", url, f.Size)
				}
				if err := os.WriteFile(f.Path, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
				var announced []AddedFile
				e.m.cfg.OnAdded = func(_ string, files []AddedFile) { announced = append(announced, files...) }
				resp, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash})
				if mode == "only conflicts" {
					if statusOf(t, err) != http.StatusUnprocessableEntity || readFile(t, f.Path) != data {
						t.Fatalf("got %v, want refusal without writing", err)
					}
					return
				}
				if err != nil || resp.AlreadyPresent || len(announced) != 1 || announced[0].FileIndex != good.ID || readFile(t, f.Path) == data {
					t.Fatalf("malformed stub survived, response = %+v, error = %v", resp, err)
				}
			})
		}
	}
}

func TestLegacyPackFallbackRejectsHashPrefixCollision(t *testing.T) {
	const incoming = "1111111122222222333333334444444455555555"
	const foreign = "11111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	for _, policy := range []string{"", ReplaceNever} {
		for _, where := range []string{"row", "stub"} {
			t.Run(where+"/"+policy, func(t *testing.T) {
				old := FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}
				good := FileStat{ID: 2, Path: "Show.S01E01.mkv", Length: 20 << 20}
				e := newCharEnv(t, old, good)
				f := legacyPackFile(t, e, 1, old, incoming)
				key := EpisodeKey("Show", 1, 1)
				row := e.reg.rows[key]
				if where == "row" {
					row.Hash = foreign
					e.reg.rows[key] = row
				} else if err := WriteStub(f.Path, e.m.streamURL(foreign, old.ID), f.Size, foreign, ""); err != nil {
					t.Fatal(err)
				}
				before := readFile(t, f.Path)
				resp, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: incoming, Replace: policy})
				if statusOf(t, err) != http.StatusConflict || resp != nil || e.reg.rows[key] != row || readFile(t, f.Path) != before {
					t.Fatalf("expected 409 without writing, response = %+v, error = %v", resp, err)
				}
			})
		}
	}
}

func TestLegacyPackWarmRetryRepairsFallbackOnce(t *testing.T) {
	old := FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}
	good := FileStat{ID: 2, Path: "Show.S01E01.mkv", Length: 20 << 20}
	e := newCharEnv(t, old, good)
	e.m.cfg.WarmPolicies = &WarmPolicies{cold: make(map[string]*coldRelease)}
	f := legacyPackFile(t, e, 1, good, charPackHash)
	valid := readFile(t, f.Path)
	key := EpisodeKey("Show", 1, 1)
	row := e.reg.rows[key]
	broken := fmt.Sprintf("broken?link=%s&index=%d", charPackHash, good.ID)
	if err := WriteStub(f.Path, broken, f.Size, charPackHash, ""); err != nil {
		t.Fatal(err)
	}
	var announced []AddedFile
	e.m.cfg.OnAdded = func(_ string, files []AddedFile) { announced = append(announced, files...) }
	req := AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, WarmPolicy: WarmNormal}
	for _, alreadyPresent := range []bool{false, true} {
		resp, err := e.add(req)
		if err != nil || resp.AlreadyPresent != alreadyPresent || !reflect.DeepEqual(resp.Files, []AddedFile{f}) {
			t.Fatalf("want already_present=%t, response = %+v, error = %v", alreadyPresent, resp, err)
		}
		if readFile(t, f.Path) != valid || e.reg.rows[key] != row || !reflect.DeepEqual(announced, []AddedFile{f}) {
			t.Fatalf("expected one repair and an unchanged row, announcements = %+v", announced)
		}
	}
}

func TestLegacyPackFallbackOutputCleanup(t *testing.T) {
	for _, mode := range []string{"normalized prior path", "stale sibling", "stale sibling on warm retry"} {
		t.Run(mode, func(t *testing.T) {
			old := FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}
			good := FileStat{ID: 2, Path: "Show.S01E01.mkv", Length: 20 << 20}
			e := newCharEnv(t, old, good)
			req := AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, Replace: ReplaceAlways}
			key := EpisodeKey("Show", 1, 1)
			path := filepath.Join(e.tv, "Show", "Season.01", EpisodeFilename("Show", 1, 1, charPackHash[:8]))
			want := 1
			if mode == "normalized prior path" {
				legacyPackFile(t, e, 1, old, charPackHash)
				row := e.reg.rows[key]
				row.FilePath = filepath.Dir(path) + "/./" + filepath.Base(path)
				e.reg.rows[key] = row
			} else {
				want = 2
				e.eng.files = append(e.eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20})
				sibling := EpisodeKey("Show", 1, 2)
				e.reg.rows[sibling] = metadb.EpisodeEntry{EpisodeKey: sibling, Hash: charOtherHash, FilePath: path}
				if mode == "stale sibling on warm retry" {
					legacyPackFile(t, e, 1, good, charPackHash)
					e.m.cfg.WarmPolicies = &WarmPolicies{cold: make(map[string]*coldRelease)}
					req.WarmPolicy = WarmNormal
				}
			}
			resp, err := e.add(req)
			if err != nil || resp.AlreadyPresent || len(resp.Files) != want || resp.Files[0].FileIndex != good.ID || resp.Files[0].Path != path {
				t.Fatalf("expected the eligible episode, response = %+v, error = %v", resp, err)
			}
			if readStubOnly(path).FileIndex != good.ID || e.reg.rows[key].FilePath != path || len(resp.Replaced) != 0 || len(e.eng.removed) != 0 {
				t.Fatal("cleanup treated the returned episode as an old release")
			}
		})
	}
}

func TestLegacyPackProbeParentSwap(t *testing.T) {
	old := FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}
	e := newCharEnv(t, old, FileStat{ID: 2, Path: "Show.S01E02.mkv", Length: 20 << 20})
	f := legacyPackFile(t, e, 1, old, charPackHash)
	other := filepath.Join(e.tv, "previous", filepath.Base(f.Path))
	if err := WriteStub(other, e.m.streamURL(charOtherHash, 3), 20<<20, charOtherHash, ""); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(e.tv, "alias")
	if err := os.Symlink("previous", alias); err != nil {
		t.Fatal(err)
	}
	key := EpisodeKey("Show", 1, 2)
	e.reg.rows[key] = metadb.EpisodeEntry{EpisodeKey: key, Hash: charOtherHash, FilePath: filepath.Join(alias, filepath.Base(f.Path))}
	physical, err := filepath.EvalSymlinks(other)
	if err != nil {
		t.Fatal(err)
	}
	// Cancellation occurs between identifying the old stub and removing it.
	var done func()
	var ok, swapped bool
	done, ok = e.m.admitProbe(physical, charOtherHash, func() {
		defer done()
		if err := os.Remove(alias); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("Show", "Season.01"), alias); err != nil {
			t.Fatal(err)
		}
		swapped = true
	})
	if !ok {
		t.Fatal("probe was not admitted")
	}
	resp, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: charPackHash, Replace: ReplaceAlways})
	if err != nil || !swapped || len(resp.Replaced) != 1 || resp.Replaced[0].FileIndex != 3 {
		t.Fatalf("expected old release cleanup, response = %+v, error = %v", resp, err)
	}
	if readStubOnly(f.Path).FileIndex != old.ID || exists(other) {
		t.Fatal("cleanup followed the swapped parent instead of removing the checked file")
	}
}
