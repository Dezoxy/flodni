package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flodni/internal/library"
)

func TestSubtitlePassInventoryCountsAndSelectsDistinctKeys(t *testing.T) {
	source := t.TempDir()
	hashA, hashB := strings.Repeat("a", 40), strings.Repeat("b", 40)
	const size = 80 << 20
	stub := func(relative, hash string, index int) string {
		t.Helper()
		path := filepath.Join(source, relative)
		url := fmt.Sprintf("http://127.0.0.1:8090/stream?link=%s&index=%d&play", hash, index)
		if err := library.WriteStub(path, url, size, hash, ""); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stub("movies/z.mkv", hashB, 1)
	first := stub("movies/a.mkv", hashB, 1)
	stub("movies/another.mkv", hashA, 1)
	tv := stub("tv/Series/episode.mkv", hashA, 2)
	leaf := filepath.Join(source, "tv", "alias.mkv")
	if err := os.Symlink(tv, leaf); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "tv", "bad.mkv"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	priority, _ := subtitlePlanKeyDigest(subtitleFileKey{hash: hashB, fileID: 1, size: size})
	items, census, err := inventorySubtitlePass(t.Context(), source, 1, [][32]byte{priority}, nil)
	want := subtitlePassCensus{Movies: 3, TV: 3, Duplicates: 1, Invalid: 2}
	if err != nil || len(items) != 2 || census != want {
		t.Fatalf("pilot results=%d census=%+v err=%v, want 2 and %+v", len(items), census, err, want)
	}
	if items[0].path != tv || items[1].path != first || items[1].digest != priority {
		t.Fatal("pilot did not keep its priority key, deterministic alias, or engine order")
	}
	items, census, err = inventorySubtitlePass(t.Context(), source, 0, nil, nil)
	if err != nil || len(items) != 3 || census != want {
		t.Fatalf("complete inventory results=%d census=%+v err=%v", len(items), census, err)
	}
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	if library.MatchesSubtitleStub(source, first, hashB, 1, size) {
		t.Fatal("removed path still matches its snapshot")
	}
	stub("movies/a.mkv", hashB, 2)
	if library.MatchesSubtitleStub(source, first, hashB, 1, size) {
		t.Fatal("same-size replacement matched the requested index")
	}
}

func TestSubtitlePassInventoryRejectsSymlinkRoot(t *testing.T) {
	source := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(source, "movies")); err != nil {
		t.Fatal(err)
	}
	rows, _, err := inventorySubtitlePass(t.Context(), source, 0, nil, nil)
	if err == nil || rows != nil || strings.Contains(err.Error(), source) {
		t.Fatalf("symlinked movie library was not rejected cleanly: %v", err)
	}
}
