package library

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMovieStubPublication(t *testing.T) {
	e := newCharEnv(t)
	path := e.m.moviePath(AddRequest{Title: "Movie"}, charPackHash)
	write := func(index int) os.FileInfo {
		t.Helper()
		if err := e.m.writeStub(path, e.m.streamURL(charPackHash, index), 1000, charPackHash, ""); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st, err := readStub(path); err != nil || st.FileIndex != index || st.Hash != charPackHash || info.Mode().Perm() != 0o644 {
			t.Fatalf("published stub = %+v, mode = %v, err = %v", st, info.Mode(), err)
		}
		return info
	}
	first := write(1)
	if !os.SameFile(first, write(1)) {
		t.Error("identical movie stub was replaced")
	}
	if os.SameFile(first, write(2)) {
		t.Error("changed movie stub was written in place")
	}
}

func TestMovieStubPublicationStaysWithinMoviesDir(t *testing.T) {
	e := newCharEnv(t)
	outside := t.TempDir()
	rmMkdir(t, e.movies)
	link := filepath.Join(e.movies, "alias")
	rmLink(t, outside, link)
	for _, parent := range []string{e.tv, link, filepath.Join(link, "new")} {
		path := filepath.Join(parent, "Movie.mkv")
		if err := e.m.writeStub(path, e.m.streamURL(charPackHash, 1), 1000, charPackHash, ""); err == nil {
			t.Errorf("accepted movie path outside MoviesDir: %s", path)
		}
	}
	if _, err := os.Stat(e.tv); !os.IsNotExist(err) {
		t.Errorf("unexpected TV directory, stat error = %v", err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("outside directory = %v, err = %v", entries, err)
	}
}

func TestMovieStubPublicationRefusesSymlinkAsIdenticalStub(t *testing.T) {
	e := newCharEnv(t)
	target := filepath.Join(t.TempDir(), "outside.mkv")
	rmStub(t, e, target)
	rmMkdir(t, e.movies)
	path := filepath.Join(e.movies, "Movie.mkv")
	rmLink(t, target, path)
	if err := e.m.writeStub(path, e.m.streamURL(charHash, 1), 1000, charHash, ""); err == nil {
		t.Fatal("accepted a symlink as an identical movie stub")
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatalf("existing link = %q, err = %v", got, err)
	}
}
