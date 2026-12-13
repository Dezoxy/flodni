package vfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestShortEpisodeVideoMetadataRequiresFiledTVIdentity(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "configured-series")
	const hash = "0123456789abcdef0123456789abcdef01234567"
	const canonical = "Example_Show (2001)/Season.08/Example_Show_S08E01_01234567.mkv"
	url := "http://localhost/stream?link=" + hash + "&index=1&play"
	for _, test := range []struct {
		name, path, url string
		size            int64
		valid           bool
	}{
		{"canonical TV", filepath.Join(tv, canonical), url, MinEpisodeFileSize, true},
		{"shorter than 5 MiB", filepath.Join(tv, canonical), url, MinEpisodeFileSize - 1, false},
		{"different root", filepath.Join(root, "configured-series-other", canonical), url, MinEpisodeFileSize, false},
		{"movie copy with TV name", filepath.Join(root, "movies", canonical), url, MinEpisodeFileSize, false},
		{"ordinary video", filepath.Join(root, "movies", "ordinary.mkv"), url, MinFileSize, true},
		{"season mismatch", filepath.Join(tv, "Example_Show (2001)/Season.09/Example_Show_S08E01_01234567.mkv"), url, MinEpisodeFileSize, false},
		{"show mismatch", filepath.Join(tv, "Other_Show/Season.08/Example_Show_S08E01_01234567.mkv"), url, MinEpisodeFileSize, false},
		{"hash mismatch", filepath.Join(tv, canonical), "http://localhost/stream?link=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa&index=1", MinEpisodeFileSize, false},
		{"missing index", filepath.Join(tv, canonical), "http://localhost/stream?link=" + hash, MinEpisodeFileSize, false},
		{"lookalike query", filepath.Join(tv, canonical), "http://localhost/stream?notlink=" + hash + "&index=1", MinEpisodeFileSize, false},
		{"ambiguous resolver", filepath.Join(tv, canonical), "http://localhost/stream?notindex=2&link=" + hash + "&index=1", MinEpisodeFileSize, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Dir(test.path), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(test.path, fmt.Appendf(nil, "%s\n%d\n", test.url, test.size), 0600); err != nil {
				t.Fatal(err)
			}
			meta, err := ReadVideoMetadata(test.path, tv)
			if test.valid {
				if err != nil || meta.Size != test.size {
					t.Fatalf("metadata = %+v, %v, want size %d", meta, err, test.size)
				}
			} else if !errors.Is(err, ErrInvalidSize) {
				t.Fatalf("error = %v, want invalid size", err)
			}
		})
	}
}

func TestShortEpisodeVideoMetadataRejectsAliasDirectories(t *testing.T) {
	root := t.TempDir()
	tv := filepath.Join(root, "tv")
	const rel = "Example/Season.01/Example_S01E01_01234567.mkv"
	actual := filepath.Join(root, "actual")
	file := filepath.Join(actual, rel)
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	stub := []byte("http://localhost/stream?link=0123456789abcdef0123456789abcdef01234567&index=1\n5242880\n")
	if err := os.WriteFile(file, stub, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actual, tv); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadVideoMetadata(filepath.Join(tv, rel), tv); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("root alias error = %v, want invalid size", err)
	}
	if err := os.Remove(tv); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tv, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(actual, "Example"), filepath.Join(tv, "Example")); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadVideoMetadata(filepath.Join(tv, rel), tv); !errors.Is(err, ErrInvalidSize) {
		t.Fatalf("show alias error = %v, want invalid size", err)
	}
}
