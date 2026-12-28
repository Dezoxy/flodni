package library

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"flodni/internal/metadb"
)

const (
	sharedIncoming = "1111111122222222333333334444444455555555"
	sharedPrior    = "11111111aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func sharedEpisode(t *testing.T) (*charEnv, *recEngine, AddedFile, AddRequest) {
	t.Helper()
	e := newCharEnv(t)
	eng := &recEngine{}
	eng.files = []FileStat{{ID: 2, Path: "Show.S01E01.mkv", Length: 20 << 20}}
	e.eng, e.m.cfg.GoStorm = &eng.replaceEngine, eng
	old := legacyPackFile(t, e, 1, FileStat{ID: 7, Length: 100 << 20}, sharedPrior)
	return e, eng, old, AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: sharedIncoming}
}

func TestSamePathPolicy(t *testing.T) {
	for _, kind := range []string{"single", "pack", "preview"} {
		for _, tc := range []struct {
			name, policy string
			score        int
			keep         bool
		}{
			{"never", ReplaceNever, 9, true},
			{"equal", ReplaceIfBetter, 5, true},
			{"lower", ReplaceIfBetter, 4, true},
			{"higher", ReplaceIfBetter, 6, false},
			{"always", ReplaceAlways, 0, false},
			{"default", "", 0, false},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				e, eng, old, req := sharedEpisode(t)
				if kind != "pack" {
					req.Episode = 1
				}
				req.DryRun = kind == "preview"
				req.Replace, req.QualityScore = tc.policy, tc.score
				key := EpisodeKey("Show", 1, 1)
				row, before := e.reg.rows[key], readFile(t, old.Path)
				var events []string
				e.m.cfg.InvalidateReplacedPath = func(p string) {
					if p != old.Path {
						t.Fatal("wrong invalidation path")
					}
					events = append(events, "invalidate")
				}
				e.m.cfg.OnAdded = func(h string, files []AddedFile) {
					if h != sharedIncoming || len(files) != 1 || files[0].FileIndex != 2 {
						t.Fatal("wrong release announced")
					}
					events = append(events, "added")
				}
				resp, err := e.add(req)
				if err != nil {
					t.Fatal(err)
				}
				if tc.keep || req.DryRun {
					if readFile(t, old.Path) != before || e.reg.rows[key] != row || len(events) > 0 || eng.reads != 0 {
						t.Fatal("changed the original release or sampled a refusal or preview")
					}
					if kind != "pack" && len(eng.seen()) != 0 {
						t.Fatalf("unexpected engine calls %v", eng.seen())
					}
					if req.DryRun && (!resp.DryRun || resp.Readability != ReadabilityUnchecked) {
						t.Fatalf("preview = %+v", resp)
					}
				}
				if tc.keep {
					if resp.Decision != DecisionKept || len(resp.Files) != 0 || len(resp.Skipped) != 1 || len(resp.Replaced) != 0 {
						t.Fatalf("refusal = %+v", resp)
					}
					if kind == "pack" && !reflect.DeepEqual(eng.removed, []string{sharedIncoming}) {
						t.Fatalf("removed %v", eng.removed)
					}
					return
				}
				if len(resp.Files) != 1 || resp.Files[0].Path != old.Path {
					t.Fatalf("files = %+v", resp.Files)
				}
				if req.DryRun || req.Replace != "" {
					want := []ReplacedFile{{Path: old.Path, Hash: sharedPrior, FileIndex: 7}}
					if resp.Decision != DecisionReplaced || !reflect.DeepEqual(resp.Replaced, want) {
						t.Fatalf("replacement = %+v", resp)
					}
				} else if resp.Decision != "" || len(resp.Replaced) != 0 {
					t.Fatal("default response changed shape")
				}
				if req.DryRun {
					return
				}
				st := readStubOnly(old.Path)
				if st.Hash != sharedIncoming || st.FileIndex != 2 || e.reg.rows[key].Hash != sharedIncoming || !reflect.DeepEqual(eng.readIDs, []int{2}) ||
					!reflect.DeepEqual(eng.removed, []string{sharedPrior}) || !reflect.DeepEqual(events, []string{"invalidate", "added"}) {
					t.Fatalf("stub=%+v reads=%v removed=%v events=%v", st, eng.readIDs, eng.removed, events)
				}
			})
		}
	}
}

func TestSamePathUnreadable(t *testing.T) {
	for _, episode := range []int{0, 1} {
		t.Run(fmt.Sprintf("episode %d", episode), func(t *testing.T) {
			e, eng, old, req := sharedEpisode(t)
			req.Episode = episode
			eng.readErr = errors.New("no peers")
			before := readFile(t, old.Path)
			key := EpisodeKey("Show", 1, 1)
			row := e.reg.rows[key]
			e.m.cfg.OnAdded = func(string, []AddedFile) { t.Error("announced failed replacement") }
			e.m.cfg.InvalidateReplacedPath = func(string) { t.Error("invalidated the original") }
			_, err := e.add(req)
			if statusOf(t, err) != http.StatusUnprocessableEntity || readFile(t, old.Path) != before || e.reg.rows[key] != row ||
				!reflect.DeepEqual(eng.readIDs, []int{2}) || !reflect.DeepEqual(eng.removed, []string{sharedIncoming}) {
				t.Fatalf("error %v, reads %v, removed %v", err, eng.readIDs, eng.removed)
			}
		})
	}
}

func TestSamePathMixedPack(t *testing.T) {
	e, eng, old, req := sharedEpisode(t)
	eng.files = append(eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20}, FileStat{ID: 4, Path: "Show.S01E03.mkv", Length: 20 << 20}, FileStat{ID: 5, Path: "Show.S01E04.mkv", Length: 20 << 20})
	second := legacyPackFile(t, e, 2, FileStat{ID: 8, Length: 100 << 20}, sharedPrior)
	key := EpisodeKey("Show", 1, 2)
	row := e.reg.rows[key]
	row.QualityScore = 10
	e.reg.rows[key] = row
	cold := &WarmPolicies{cold: map[string]*coldRelease{sharedPrior: newColdRelease()}}
	cold.recordFiles(sharedPrior, []AddedFile{old, second})
	e.m.cfg.WarmPolicies = cold
	req.Replace, req.QualityScore, req.WarmPolicy = ReplaceIfBetter, 6, WarmNormal
	resp, err := e.add(req)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(eng.readIDs)
	if len(resp.Files) != 3 || len(resp.Replaced) != 1 || resp.Replaced[0].FileIndex != 7 || len(resp.Skipped) != 1 || resp.Skipped[0].Episode != 2 ||
		!reflect.DeepEqual(eng.readIDs, []int{2, 5}) || len(eng.removed) > 0 {
		t.Fatalf("result = %+v, read %v, removed %v", resp, eng.readIDs, eng.removed)
	}
	if readStubOnly(second.Path).Hash != sharedPrior || e.reg.rows[key] != row || cold.ColdFiles() != 1 || cold.cold[sharedPrior].paths[second.Path] != second.FileIndex {
		t.Fatal("lost the remaining old episode or its policy")
	}
}

func TestSamePathPackRollback(t *testing.T) {
	e, eng, old, req := sharedEpisode(t)
	eng.files = append(eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20})
	bad := filepath.Join(filepath.Dir(old.Path), EpisodeFilename("Show", 1, 2, sharedIncoming[:8]))
	if err := os.Mkdir(bad, 0700); err != nil {
		t.Fatal(err)
	}
	key := EpisodeKey("Show", 1, 1)
	before, row := readFile(t, old.Path), e.reg.rows[key]
	e.m.cfg.OnAdded = func(string, []AddedFile) { t.Error("announced rolled back release") }
	e.m.cfg.InvalidatePath = func(string) { t.Error("rollback announced a removal") }
	var invalidated []string
	e.m.cfg.InvalidateReplacedPath = func(path string) { invalidated = append(invalidated, path) }
	_, err := e.add(req)
	if statusOf(t, err) != http.StatusInternalServerError || readFile(t, old.Path) != before || e.reg.rows[key] != row || eng.reads != 2 || slices.Contains(eng.removed, sharedPrior) || !slices.Equal(invalidated, []string{old.Path}) {
		t.Fatalf("error %v, read %v, removed %v", err, eng.readIDs, eng.removed)
	}
}

type changedOwnerRegistry struct {
	*memRegistry
	reads  int
	change func()
}

func (r *changedOwnerRegistry) GetEpisode(key string) (*metadb.EpisodeEntry, bool, error) {
	r.reads++
	if r.reads == 2 {
		r.change()
	}
	return r.memRegistry.GetEpisode(key)
}

func TestSamePathChangedDuringAdd(t *testing.T) {
	for _, change := range []string{"row", "stub"} {
		t.Run(change, func(t *testing.T) {
			e, _, old, req := sharedEpisode(t)
			key := EpisodeKey("Show", 1, 1)
			e.m.cfg.Registry = &changedOwnerRegistry{memRegistry: e.reg, change: func() {
				if change == "row" {
					delete(e.reg.rows, key)
				} else if err := WriteStub(old.Path, e.m.streamURL(sharedPrior, 9), old.Size, sharedPrior, ""); err != nil {
					t.Fatal(err)
				}
			}}
			_, err := e.add(req)
			if statusOf(t, err) != http.StatusConflict || readStubOnly(old.Path).Hash != sharedPrior {
				t.Fatalf("replacement failed to stop: %v", err)
			}
			if change == "row" && e.reg.rows[key].Hash != "" || change == "stub" && readStubOnly(old.Path).FileIndex != 9 {
				t.Fatal("undid an intervening change")
			}
		})
	}
}

func TestSamePathProbeRevalidation(t *testing.T) {
	for _, change := range []bool{false, true} {
		t.Run(fmt.Sprintf("changed=%t", change), func(t *testing.T) {
			e, _, old, req := sharedEpisode(t)
			path, err := filepath.EvalSymlinks(old.Path)
			if err != nil {
				t.Fatal(err)
			}
			var events []string
			var done func()
			var ok bool
			done, ok = e.m.admitProbe(path, sharedPrior, func() {
				defer done()
				events = append(events, "cancel")
				if change {
					if err := WriteStub(old.Path, e.m.streamURL(sharedPrior, 8), old.Size, sharedPrior, ""); err != nil {
						t.Fatal(err)
					}
				}
			})
			if !ok {
				t.Fatal("probe refused")
			}
			e.m.cfg.InvalidateReplacedPath = func(string) {
				if finish, ok := e.m.admitProbe(path, sharedIncoming, func() {}); ok {
					finish()
					t.Error("probe resumed before invalidation")
				}
				events = append(events, "invalidate")
			}
			_, err = e.add(req)
			if change {
				if statusOf(t, err) != http.StatusConflict || readStubOnly(old.Path).FileIndex != 8 || !reflect.DeepEqual(events, []string{"cancel"}) {
					t.Fatalf("error %v, events %v", err, events)
				}
			} else if err != nil || !reflect.DeepEqual(events, []string{"cancel", "invalidate"}) {
				t.Fatalf("error %v, events %v", err, events)
			}
			finish, ok := e.m.admitProbe(path, sharedIncoming, func() {})
			if !ok {
				t.Fatal("probe reservation leaked")
			}
			finish()
		})
	}
}

func TestSamePathFallbackAndDistinctReplacement(t *testing.T) {
	e, eng, _, req := sharedEpisode(t)
	eng.files = append(eng.files, FileStat{ID: 1, Path: "Season 0/101.mkv", Length: 100 << 20}, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20}, FileStat{ID: 4, Path: "Show.S01E03.mkv", Length: 20 << 20})
	legacyPackFile(t, e, 2, FileStat{ID: 8, Length: 100 << 20}, sharedPrior)
	third := legacyPackFile(t, e, 3, FileStat{ID: 9, Length: 100 << 20}, charOtherHash)
	req.Replace = ReplaceAlways
	resp, err := e.add(req)
	if err != nil || len(resp.Replaced) != 3 || exists(third.Path) || len(eng.removed) != 2 {
		t.Fatalf("result = %+v, error %v, removed %v", resp, err, eng.removed)
	}
	for _, f := range resp.Files {
		if readStubOnly(f.Path).Hash != sharedIncoming {
			t.Fatalf("missing episode %d", f.Episode)
		}
	}
}

func TestSamePathUnverifiedOwner(t *testing.T) {
	for _, owner := range []string{"missing", "incoming", "elsewhere"} {
		for _, kind := range []string{"single", "preview", "pack", "never"} {
			t.Run(owner+"/"+kind, func(t *testing.T) {
				e, eng, old, req := sharedEpisode(t)
				key := EpisodeKey("Show", 1, 1)
				row := e.reg.rows[key]
				switch owner {
				case "missing":
					delete(e.reg.rows, key)
				case "incoming":
					row.Hash = sharedIncoming
					e.reg.rows[key] = row
				case "elsewhere":
					row.FilePath += ".missing"
					e.reg.rows[key] = row
				}
				if kind != "pack" {
					req.Episode = 1
				}
				if kind == "never" {
					req.Replace = ReplaceNever
				}
				req.DryRun = kind == "preview"
				before, row := readFile(t, old.Path), e.reg.rows[key]
				resp, err := e.add(req)
				if err == nil || statusOf(t, err) != http.StatusConflict || resp != nil || eng.reads != 0 ||
					kind != "pack" && len(eng.seen()) != 0 || readFile(t, old.Path) != before || e.reg.rows[key] != row {
					t.Fatalf("response %+v, error %v, engine %v, reads %d", resp, err, eng.seen(), eng.reads)
				}
			})
		}
	}
}

func TestSamePathNormalizedOwner(t *testing.T) {
	e, eng, old, req := sharedEpisode(t)
	second := legacyPackFile(t, e, 3, FileStat{ID: 8, Length: 100 << 20}, sharedPrior)
	eng.files = append(eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: old.Size})
	firstKey, staleKey := EpisodeKey("Show", 1, 1), EpisodeKey("Show", 1, 2)
	row := e.reg.rows[firstKey]
	row.FilePath = filepath.Dir(old.Path) + "/./" + filepath.Base(old.Path)
	row.Hash = strings.ToUpper(row.Hash)
	e.reg.rows[firstKey] = row
	e.reg.rows[staleKey] = metadb.EpisodeEntry{EpisodeKey: staleKey, FilePath: old.Path, Hash: charOtherHash}
	cold := &WarmPolicies{cold: map[string]*coldRelease{sharedPrior: newColdRelease()}}
	cold.recordFiles(sharedPrior, []AddedFile{old, second})
	e.m.cfg.WarmPolicies = cold
	req.Replace = ReplaceAlways
	resp, err := e.add(req)
	if err != nil || len(resp.Replaced) != 1 || resp.Replaced[0].Hash != sharedPrior || len(resp.Files) != 2 || len(eng.removed) != 0 {
		t.Fatalf("response %+v, error %v, removed %v", resp, err, eng.removed)
	}
	for _, f := range resp.Files {
		if readStubOnly(f.Path).Hash != sharedIncoming {
			t.Fatalf("wrong owner on episode %d", f.Episode)
		}
	}
	if cold.ColdFiles() != 1 || cold.cold[sharedPrior].paths[second.Path] != 8 {
		t.Fatalf("cold paths %v", cold.cold[sharedPrior].paths)
	}
}

func TestSamePathMissingStub(t *testing.T) {
	e, eng, old, req := sharedEpisode(t)
	if err := os.Remove(old.Path); err != nil {
		t.Fatal(err)
	}
	req.Replace, req.Episode = ReplaceNever, 1
	for _, preview := range []bool{true, false} {
		req.DryRun = preview
		resp, err := e.add(req)
		if err != nil || resp.Decision != DecisionAdded || len(resp.Replaced) != 0 || eng.reads != 0 {
			t.Fatalf("response %+v, error %v, reads %d", resp, err, eng.reads)
		}
	}
	if readStubOnly(old.Path).Hash != sharedIncoming {
		t.Fatal("missing stub not repaired")
	}
}

func TestSamePathDoesNotAnnounceRemoval(t *testing.T) {
	e, _, _, req := sharedEpisode(t)
	key := EpisodeKey("Show", 1, 1)
	e.m.cfg.InvalidatePath = func(string) { delete(e.reg.rows, key) }
	if _, err := e.add(req); err != nil {
		t.Fatal(err)
	}
	if e.reg.rows[key].Hash != sharedIncoming {
		t.Fatal("removal hook deleted the replacement row")
	}
}

func TestSamePathRefusedOwnerStaleSibling(t *testing.T) {
	e, eng, old, req := sharedEpisode(t)
	eng.files = append(eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: old.Size})
	key := EpisodeKey("Show", 1, 2)
	e.reg.rows[key] = metadb.EpisodeEntry{EpisodeKey: key, FilePath: old.Path, Hash: charOtherHash}
	req.Replace, req.QualityScore = ReplaceIfBetter, 4
	resp, err := e.add(req)
	if err != nil || len(resp.Skipped) != 1 || len(resp.Files) != 1 || resp.Files[0].Episode != 2 || len(resp.Replaced) != 0 || !exists(old.Path) || readStubOnly(old.Path).Hash != sharedPrior {
		t.Fatalf("response %+v, error %v, original exists %t", resp, err, exists(old.Path))
	}
}

func TestSamePathConcurrentRemoval(t *testing.T) {
	e, eng, old, req := sharedEpisode(t)
	eng.files = append(eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: old.Size})
	other := legacyPackFile(t, e, 2, FileStat{ID: 1, Length: old.Size}, charOtherHash)
	// Removal owns the second key. The add must release its first key
	// without writing either episode or waiting for the removal.
	defer e.m.removalLocks.Lock(charOtherHash)()
	_, err := e.add(req)
	if statusOf(t, err) != http.StatusConflict || readStubOnly(old.Path).Hash != sharedPrior || readStubOnly(other.Path).Hash != charOtherHash {
		t.Fatalf("add while removing = %v", err)
	}
	unlock, ok := e.m.removalLocks.TryLock(sharedPrior)
	if !ok {
		t.Fatal("previous owner's lock leaked")
	}
	unlock()
}

type failSharedSibling struct{ *packCleanupRegistry }

func (r failSharedSibling) UpsertEpisode(key string, row metadb.EpisodeEntry) error {
	if key == EpisodeKey("Show", 1, 2) {
		return r.packCleanupRegistry.UpsertEpisode(key, row)
	}
	return r.memRegistry.UpsertEpisode(key, row)
}

func TestSamePathPinnedSeason(t *testing.T) {
	for _, tc := range []struct {
		name              string
		score             int
		rollback, sibling bool
	}{
		{"rollback", 6, true, false},
		{"sibling rollback after refusal", 4, true, true},
		{"sibling rollback after replacement", 6, true, true},
		{"cleanup after refusal", 4, false, false},
		{"cleanup after replacement", 6, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, eng, old, req := sharedEpisode(t)
			season := filepath.Dir(old.Path)
			show, name := filepath.Dir(season), filepath.Base(old.Path)
			first, second := filepath.Join(show, "A"), filepath.Join(show, "B")
			if err := os.Rename(season, first); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("A", season); err != nil {
				t.Fatal(err)
			}
			a, b := filepath.Join(first, name), filepath.Join(second, name)
			if err := WriteStub(b, e.m.streamURL(charOtherHash, 11), old.Size, charOtherHash, ""); err != nil {
				t.Fatal(err)
			}
			original, unrelated := readFile(t, a), readFile(t, b)
			key := EpisodeKey("Show", 1, 1)
			row := e.reg.rows[key]
			sibling := EpisodeFilename("Show", 1, 2, sharedIncoming[:8])
			newFile, other := filepath.Join(first, sibling), filepath.Join(second, sibling)
			if !tc.rollback || tc.sibling {
				eng.files = append(eng.files, FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: old.Size})
			}
			if tc.sibling {
				if err := WriteStub(other, e.m.streamURL(charOtherHash, 12), old.Size, charOtherHash, ""); err != nil {
					t.Fatal(err)
				}
			} else if !tc.rollback {
				stale := EpisodeKey("Show", 1, 2)
				e.reg.rows[stale] = metadb.EpisodeEntry{EpisodeKey: stale, FilePath: a, Hash: charOtherHash}
			}
			swapped := false
			reg := &packCleanupRegistry{memRegistry: e.reg, fail: tc.rollback, change: func() {
				if swapped {
					return
				}
				if tc.sibling && readStubOnly(newFile).Hash != sharedIncoming {
					t.Fatal("expected sibling before registration")
				}
				if tc.score > row.QualityScore && readStubOnly(a).Hash != sharedIncoming {
					t.Fatal("expected the new stub before registration")
				}
				if err := os.Remove(season); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("B", season); err != nil {
					t.Fatal(err)
				}
				swapped = true
			}}
			e.m.cfg.Registry = reg
			if tc.sibling {
				e.m.cfg.Registry = failSharedSibling{reg}
			}
			req.Replace, req.QualityScore = ReplaceIfBetter, tc.score
			_, err := e.add(req)
			if tc.rollback {
				if statusOf(t, err) != http.StatusInternalServerError || e.reg.rows[key] != row {
					t.Fatalf("rollback error %v, row %+v", err, e.reg.rows[key])
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.sibling && (exists(newFile) || !exists(other) || readStubOnly(other).FileIndex != 12) {
				t.Fatalf("new sibling still exists %t, unrelated sibling intact %t", exists(newFile), exists(other))
			}
			if !swapped || readFile(t, b) != unrelated {
				t.Fatal("unrelated file under the new directory was not protected")
			}
			if tc.rollback || tc.score <= row.QualityScore {
				if readFile(t, a) != original {
					t.Fatal("original episode lost")
				}
			} else if readStubOnly(a).Hash != sharedIncoming {
				t.Fatal("replacement lost")
			}
		})
	}
}

func TestSamePathRefusedOwnerOtherOutputs(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		warm, alias, rollback bool
	}{
		{name: "fresh"},
		{name: "warm alias", warm: true, alias: true},
		{name: "rollback", rollback: true},
		{name: "rollback alias", rollback: true, alias: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, eng, old, req := sharedEpisode(t)
			second := FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: old.Size}
			eng.files = append(eng.files, second, FileStat{ID: 4, Path: "Show.S01E03.mkv", Length: old.Size})
			season := filepath.Dir(old.Path)
			name := EpisodeFilename("Show", 1, 2, sharedIncoming[:8])
			target := filepath.Join(season, name)
			if tc.warm {
				legacyPackFile(t, e, 2, second, sharedIncoming)
				e.m.cfg.WarmPolicies = &WarmPolicies{cold: make(map[string]*coldRelease)}
				req.WarmPolicy = WarmNormal
			}
			key := EpisodeKey("Show", 1, 3)
			stale := metadb.EpisodeEntry{EpisodeKey: key, FilePath: target, Hash: charOtherHash}
			if tc.alias {
				alias := filepath.Join(filepath.Dir(season), "alias")
				if err := os.Symlink("Season.01", alias); err != nil {
					t.Fatal(err)
				}
				stale.FilePath = filepath.Join(alias, name)
			}
			e.reg.rows[key] = stale
			var invalidated []string
			if tc.rollback {
				e.m.cfg.InvalidatePath = func(path string) {
					if err := e.reg.DeleteEpisodesByFilePath(path); err != nil {
						t.Fatal(err)
					}
				}
				e.m.cfg.InvalidateReplacedPath = func(path string) { invalidated = append(invalidated, path) }
				eng.files = append(eng.files, FileStat{ID: 5, Path: "Show.S01E04.mkv", Length: old.Size})
				if err := os.Mkdir(filepath.Join(season, EpisodeFilename("Show", 1, 4, sharedIncoming[:8])), 0700); err != nil {
					t.Fatal(err)
				}
			}
			req.Replace, req.QualityScore = ReplaceIfBetter, 4
			resp, err := e.add(req)
			if readStubOnly(old.Path).Hash != sharedPrior {
				t.Fatal("refused episode lost")
			}
			if tc.rollback {
				if statusOf(t, err) != http.StatusInternalServerError || exists(target) || e.reg.rows[key] != stale {
					t.Fatalf("rollback error %v, target exists %t, previous row restored %t", err, exists(target), e.reg.rows[key] == stale)
				}
				third := filepath.Join(season, EpisodeFilename("Show", 1, 3, sharedIncoming[:8]))
				if !slices.Equal(invalidated, []string{third, target}) || len(e.reg.rows) != 2 {
					t.Fatalf("rollback evictions %v, remaining rows %d", invalidated, len(e.reg.rows))
				}
				return
			}
			if err != nil || len(resp.Skipped) != 1 || resp.Skipped[0].Episode != 1 || len(resp.Files) != 2 || len(resp.Replaced) != 0 || !exists(target) {
				t.Fatalf("error %v, target exists %t, response %+v", err, exists(target), resp)
			}
			for _, f := range resp.Files {
				if readStubOnly(f.Path).Hash != sharedIncoming {
					t.Fatalf("wrong owner for episode %d", f.Episode)
				}
			}
		})
	}
}

func TestSamePathFirstSiblingRollback(t *testing.T) {
	for _, change := range []string{"parent", "first file", "replacement file"} {
		t.Run(change, func(t *testing.T) {
			e := newCharEnv(t, FileStat{ID: 2, Path: "Show.S01E01.mkv", Length: 20 << 20},
				FileStat{ID: 3, Path: "Show.S01E02.mkv", Length: 20 << 20})
			old := legacyPackFile(t, e, 2, FileStat{ID: 7, Length: 100 << 20}, sharedPrior)
			season := filepath.Dir(old.Path)
			show := filepath.Dir(season)
			a, b := filepath.Join(show, "A"), filepath.Join(show, "B")
			if err := os.Rename(season, a); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("A", season); err != nil {
				t.Fatal(err)
			}
			name := EpisodeFilename("Show", 1, 1, sharedIncoming[:8])
			fresh, replaced := filepath.Join(a, name), filepath.Join(a, filepath.Base(old.Path))
			other, key := filepath.Join(b, name), EpisodeKey("Show", 1, 1)
			if change == "first file" {
				other = fresh
			} else if change == "replacement file" {
				other, key = replaced, EpisodeKey("Show", 1, 2)
			}
			foreign := metadb.EpisodeEntry{EpisodeKey: key, FilePath: other, Hash: charOtherHash}
			e.m.cfg.Registry = failSharedSibling{&packCleanupRegistry{memRegistry: e.reg, fail: true, change: func() {
				if readStubOnly(fresh).Hash != sharedIncoming || readStubOnly(replaced).Hash != sharedIncoming {
					t.Fatal("incomplete pack at failure injection")
				}
				if err := WriteStub(other, e.m.streamURL(charOtherHash, 11), old.Size, charOtherHash, ""); err != nil {
					t.Fatal(err)
				}
				if change == "parent" {
					if err := os.Remove(season); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("B", season); err != nil {
						t.Fatal(err)
					}
				} else {
					e.reg.rows[key] = foreign
				}
			}}}
			_, err := e.add(AddRequest{Type: "tv", Title: "Show", Season: 1, Hash: sharedIncoming})
			if statusOf(t, err) != http.StatusInternalServerError || !exists(other) || readStubOnly(other).Hash != charOtherHash {
				t.Fatalf("error %v, intervening file intact %t", err, exists(other) && readStubOnly(other).Hash == charOtherHash)
			}
			if change != "parent" && e.reg.rows[key] != foreign {
				t.Fatal("intervening row lost")
			}
			if change != "first file" && exists(fresh) || change != "replacement file" && readStubOnly(replaced).Hash != sharedPrior {
				t.Fatal("failed to restore unchanged siblings")
			}
		})
	}
}

func TestSamePathCleanupLinkedRoot(t *testing.T) {
	for _, tc := range []struct {
		name            string
		shared, sibling bool
	}{
		{"TV with sibling", false, true},
		{"shared library with sibling", true, true},
		{"last episode", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, eng, old, req := sharedEpisode(t)
			real := filepath.Join(filepath.Dir(e.tv), "real")
			if err := os.Rename(e.tv, real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, e.tv); err != nil {
				t.Fatal(err)
			}
			if tc.shared {
				e.m.cfg.MoviesDir = e.tv
			}
			db, err := metadb.New(filepath.Join(t.TempDir(), "state.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			p, err := LoadWarmPolicies(db, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.set(sharedPrior, true, []AddedFile{old}); err != nil {
				t.Fatal(err)
			}
			e.m.cfg.WarmPolicies = p
			var other AddedFile
			if tc.sibling {
				other = legacyPackFile(t, e, 2, FileStat{ID: 8, Length: old.Size}, sharedPrior)
			}
			// A symlink within the configured directory is not a second root.
			outside := t.TempDir()
			foreign := e.legacyStub(t, filepath.Join(outside, "unrelated.mkv"), sharedPrior)
			if err := os.Symlink(outside, filepath.Join(real, "nested")); err != nil {
				t.Fatal(err)
			}
			req.Replace = ReplaceAlways
			resp, err := e.add(req)
			if err != nil || len(resp.Replaced) != 1 || readStubOnly(old.Path).Hash != sharedIncoming {
				t.Fatalf("replacement %+v, error %v", resp, err)
			}
			cold, err := db.ColdReleases()
			if err != nil || slices.Contains(cold, sharedPrior) != tc.sibling || p.Cold(sharedPrior) != tc.sibling || slices.Contains(eng.removed, sharedPrior) == tc.sibling {
				t.Fatalf("sibling %t, persisted cold %v, removed %v, error %v", tc.sibling, cold, eng.removed, err)
			}
			if tc.sibling {
				if p.ColdFiles() != 1 || p.cold[sharedPrior].paths[other.Path] != other.FileIndex {
					t.Fatal("expected the surviving episode under the configured path")
				}
				// Cleanup checks references without expanding deletion by hash.
				_, err := e.m.Remove(t.Context(), RemoveRequest{Hash: sharedPrior})
				if statusOf(t, err) != http.StatusNotFound || readStubOnly(other.Path).Hash != sharedPrior {
					t.Fatalf("unexpected removal through configured link: %v", err)
				}
			}
			if !exists(foreign) {
				t.Fatal("followed a nested directory link")
			}
		})
	}
}

func TestSamePathCleanupUnscannableRoot(t *testing.T) {
	for _, kind := range []string{"dangling", "dangling with slash", "regular file", "link to regular file"} {
		t.Run(kind, func(t *testing.T) {
			e := newCharEnv(t)
			target := e.tv + ".target"
			if kind == "regular file" {
				target = e.tv
			}
			if !strings.HasPrefix(kind, "dangling") {
				if err := os.WriteFile(target, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if target != e.tv {
				if err := os.Symlink(target, e.tv); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "dangling with slash" {
				e.m.cfg.TVDir += "/"
			}
			if e.m.dropTorrentIfUnused(t.Context(), sharedPrior) || len(e.eng.removed) != 0 {
				t.Fatal("dropped a release without checking its configured directory")
			}
		})
	}
}

func TestSamePathCleanupRootChanged(t *testing.T) {
	e := newCharEnv(t)
	first, second := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.mkv", "b.mkv"} {
		e.legacyStub(t, filepath.Join(first, name), sharedPrior)
		e.legacyStub(t, filepath.Join(second, name), sharedIncoming)
	}
	if err := os.Symlink(first, e.tv); err != nil {
		t.Fatal(err)
	}
	visited := 0
	err := walkCleanupStubs(e.tv, func(path string, st stub, err error) error {
		if err != nil || st.Hash != sharedPrior || filepath.Dir(path) != e.tv {
			t.Fatalf("scan followed the new target or lost the configured path: %v", err)
		}
		visited++
		if visited == 1 {
			if err := os.Remove(e.tv); err != nil {
				t.Fatal(err)
			}
			return os.Symlink(second, e.tv)
		}
		return nil
	})
	if err == nil || visited != 2 {
		t.Fatalf("scan accepted a changed root or lost its initial directory: visited %d, error %v", visited, err)
	}
}
