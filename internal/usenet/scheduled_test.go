package usenet

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestScheduledRecheckSelection(t *testing.T) {
	for _, change := range []string{"unchanged", "missing", "replaced", "during"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			source := articleFixture()
			lib, err := Open(dir, source)
			if err != nil {
				t.Fatal(err)
			}
			release, err := lib.Add(t.Context(), []byte(videoNZB))
			if err != nil {
				t.Fatal(err)
			}
			before := len(source.calls)
			path := filepath.Join(dir, release.ID+".json")
			switch change {
			case "missing":
				err = os.Remove(path)
			case "replaced":
				err = os.WriteFile(path, []byte("[]"), 0600)
			case "during":
				source.check = func(context.Context, []string) error { return os.Remove(path) }
			}
			if err != nil {
				t.Fatal(err)
			}
			err = lib.RecheckScheduled(t.Context(), release.ID)
			if (change == "unchanged") != (err == nil) || err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("wrong selection result: %v", err)
			}
			want := 1
			if change == "unchanged" || change == "during" {
				want++
			}
			if len(source.checks) != want || !slices.Equal(source.checks[0], source.checks[want-1]) || len(source.calls) != before || lib.Get(release.ID) != release {
				t.Fatal("checked the wrong selection, fetched bodies or changed the catalog")
			}
		})
	}
}
