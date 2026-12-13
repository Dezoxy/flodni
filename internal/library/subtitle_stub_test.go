package library

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestMatchesSubtitleStubExactIdentityAfterReplacement(t *testing.T) {
	source := t.TempDir()
	hash := strings.Repeat("a", 40)
	nextHash := strings.Repeat("b", 40)
	const size, id = 80 << 20, 3
	movie := filepath.Join(source, "movies", "Title", "Title.mkv")
	tv := filepath.Join(source, "tv", "Show", "Season.01", "Show_S01E01_aaaaaaaa.mkv")
	stubURL := func(hash string, id int) string {
		return fmt.Sprintf("http://127.0.0.1:8090/stream?link=%s&index=%d&play", hash, id)
	}
	write := func(path, rawURL, h string, length int64) {
		t.Helper()
		if err := WriteStub(path, rawURL, length, h, ""); err != nil {
			t.Fatal(err)
		}
	}
	write(movie, stubURL(strings.ToUpper(hash), id), hash, size)
	write(tv, stubURL(hash, id), hash, 8<<20)
	if !MatchesSubtitleStub(source, movie, strings.ToUpper(hash), id, size) ||
		!MatchesSubtitleStub(source, tv, hash, id, 8<<20) {
		t.Fatal("valid movie or short TV stub was refused")
	}
	for _, tc := range []struct {
		hash string
		id   int
		size int64
	}{
		{nextHash, id, size}, {hash, 0, size}, {hash, -1, size}, {hash, id + 1, size},
		{hash, id, size + 1}, {hash, id, 0}, {"invalid", id, size},
	} {
		if MatchesSubtitleStub(source, movie, tc.hash, tc.id, tc.size) {
			t.Errorf("matched a mismatched identity: %+v", tc)
		}
	}
	write(movie, stubURL(hash, id)+"&index=4", hash, size)
	if MatchesSubtitleStub(source, movie, hash, id, size) {
		t.Error("accepted a duplicate torrent file index")
	}
	write(movie, stubURL(hash, 0), hash, size)
	if MatchesSubtitleStub(source, movie, hash, id, size) {
		t.Error("accepted a stub with no resolved file index")
	}
	write(movie, stubURL(nextHash, id), nextHash, size)
	if MatchesSubtitleStub(source, movie, hash, id, size) ||
		!MatchesSubtitleStub(source, movie, nextHash, id, size) {
		t.Error("did not observe the replacement as the current stub")
	}
	if err := os.Remove(movie); err != nil {
		t.Fatal(err)
	}
	if MatchesSubtitleStub(source, movie, nextHash, id, size) {
		t.Error("matched a removed stub")
	}
}

func TestMatchesSubtitleStubRejectsAliasesAndNonregularPaths(t *testing.T) {
	source := t.TempDir()
	hash := strings.Repeat("a", 40)
	const size, id = 80 << 20, 3
	rawURL := fmt.Sprintf("http://127.0.0.1:8090/stream?link=%s&index=%d&play", hash, id)
	valid := filepath.Join(source, "movies", "real", "Title.mkv")
	outside := filepath.Join(source, "wrong", "Title.mkv")
	for _, path := range []string{valid, outside} {
		if err := WriteStub(path, rawURL, size, hash, ""); err != nil {
			t.Fatal(err)
		}
	}
	movies := filepath.Join(source, "movies")
	leafAlias := filepath.Join(movies, "alias.mkv")
	parentAlias := filepath.Join(movies, "alias")
	rootAlias := filepath.Join(source, "tv")
	for alias, target := range map[string]string{
		leafAlias: valid, parentAlias: filepath.Dir(valid), rootAlias: movies,
	} {
		if err := os.Symlink(target, alias); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(movies, "directory.mkv")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(movies, "fifo.mkv")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(movies, "large.mkv")
	if err := os.WriteFile(large, make([]byte, maxSubtitleStubBytes+1), 0600); err != nil {
		t.Fatal(err)
	}
	txt := filepath.Join(movies, "Title.txt")
	if err := WriteStub(txt, rawURL, size, hash, ""); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		outside, leafAlias, filepath.Join(parentAlias, filepath.Base(valid)),
		filepath.Join(rootAlias, "real", filepath.Base(valid)),
		movies + "/real/../real/" + filepath.Base(valid), dir, fifo, large, txt,
	} {
		if MatchesSubtitleStub(source, path, hash, id, size) {
			t.Errorf("matched unsafe stub path %q", path)
		}
	}
}
