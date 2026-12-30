package usenet

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCatalogSkipsAndPreservesCorruptManifestAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	source := articleFixture()
	original, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	release, err := original.Add(t.Context(), []byte(videoNZB))
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(filepath.Join(original.dir, release.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, release.ID+".json")
	bad := []byte("{corrupt")
	if err := os.WriteFile(name, bad, 0600); err != nil {
		t.Fatal(err)
	}
	healthy, err := json.Marshal([]record{storedRecord()})
	if err != nil {
		t.Fatal(err)
	}
	healthyID := manifestID(healthy)
	if err := os.WriteFile(filepath.Join(dir, healthyID+".json"), healthy, 0600); err != nil {
		t.Fatal(err)
	}
	lib, err := Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	status := lib.Status()
	if status.Invalid != 1 || status.Releases != 1 || status.UsedBytes != int64(len(bad)+len(healthy)) ||
		lib.Get(healthyID) == nil || lib.Get(release.ID) != nil {
		t.Fatalf("restart status: %+v", status)
	}
	if _, err := lib.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, ErrManifestConflict) {
		t.Fatalf("re-add got %v, want manifest conflict", err)
	}
	b, err := os.ReadFile(name)
	if err != nil || !bytes.Equal(b, bad) {
		t.Fatalf("conflicting manifest changed: %q, %v", b, err)
	}
	// An operator can repair or restore the original after inspecting the file.
	if err := os.WriteFile(name, saved, 0600); err != nil {
		t.Fatal(err)
	}
	lib, err = Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	if s := lib.Status(); s.Invalid != 0 || s.Releases != 2 || lib.Get(release.ID) == nil {
		t.Fatalf("repaired status: %+v", s)
	}
}

func TestCatalogLoadLimitAndLoweredQuota(t *testing.T) {
	dir := t.TempDir()
	source := articleFixture()
	var size int64
	for _, name := range []string{"left.mkv", "also.mkv"} {
		member := storedRecord()
		member.Name = name
		data, err := json.Marshal([]record{member})
		if err != nil {
			t.Fatal(err)
		}
		size = int64(len(data))
		if err := os.WriteFile(filepath.Join(dir, manifestID(data)+".json"), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	lib, err := OpenWithQuota(dir, source, size)
	if err != nil {
		t.Fatal(err)
	}
	if s := lib.Status(); s.Releases != 2 || s.UsedBytes != size*2 || s.LimitBytes != size || s.Unloaded != 0 {
		t.Fatalf("lowered quota: %+v", s)
	}
	if _, err := lib.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, ErrCatalogFull) {
		t.Fatalf("admission above quota: %v", err)
	}
	lib, err = openCatalog(dir, source, size, size)
	if err != nil {
		t.Fatal(err)
	}
	if s := lib.Status(); s.Releases != 1 || s.Invalid != 0 || s.Unloaded != 1 || s.UsedBytes != size*2 {
		t.Fatalf("absolute load limit: %+v", s)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("absolute limit changed the catalog on disk: %v, %v", entries, err)
	}
}

func TestCatalogDoesNotVerifyOversizedCandidateAndKeepsSmallerOne(t *testing.T) {
	dir := t.TempDir()
	data, err := json.Marshal([]record{storedRecord()})
	if err != nil {
		t.Fatal(err)
	}
	id := manifestID(data)
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	large := bytes.Repeat([]byte{0xff}, len(data)+1)
	if err := os.WriteFile(filepath.Join(dir, manifestID(large)+".json"), large, 0600); err != nil {
		t.Fatal(err)
	}
	lib, err := openCatalog(dir, articleFixture(), DefaultCatalogQuotaBytes, int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if s := lib.Status(); s.Invalid != 0 || s.Unloaded != 1 || s.Releases != 1 ||
		s.UsedBytes != int64(len(data)+len(large)) || lib.Get(id) == nil {
		t.Fatalf("oversized candidate decoded or smaller release lost: %+v", s)
	}
}

func TestCatalogCountsAndPreservesCrashRemnants(t *testing.T) {
	dir := t.TempDir()
	data, err := json.Marshal([]record{storedRecord()})
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(dir, manifestID(data)+".json")
	if err := os.WriteFile(saved, data, 0600); err != nil {
		t.Fatal(err)
	}
	published := filepath.Join(dir, ".nzb-"+rand.Text())
	if err := os.Link(saved, published); err != nil {
		t.Fatal(err)
	}
	incomplete := filepath.Join(dir, ".nzb-"+rand.Text())
	if err := os.WriteFile(incomplete, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	want := int64(2*len(data) + len("partial"))
	for range 2 {
		source := articleFixture()
		lib, err := OpenWithQuota(dir, source, want)
		if err != nil {
			t.Fatal(err)
		}
		if s := lib.Status(); s.Remnants != 2 || s.Invalid != 0 || s.UsedBytes != want || s.Releases != 1 {
			t.Fatalf("crash remnant accounting: %+v", s)
		}
		if _, err := lib.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, ErrCatalogFull) {
			t.Fatalf("admission at capacity: %v", err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 3 {
		t.Fatalf("startup removed a remnant: %v, %v", entries, err)
	}
}

func TestCatalogTryStatusSkipsBusyWriter(t *testing.T) {
	lib := &Library{used: 51, limit: 128, usageKnown: true}
	// commit holds this lock through manifest publication and sync.
	lib.mu.Lock()
	result := make(chan bool, 1)
	go func() {
		_, ok := lib.TryStatus()
		result <- ok
	}()
	select {
	case ok := <-result:
		lib.mu.Unlock()
		if ok {
			t.Fatal("reported catalog status while a writer held the lock")
		}
	case <-time.After(time.Second):
		lib.mu.Unlock()
		t.Fatal("catalog summary waited for writer")
	}
	if got, ok := lib.TryStatus(); !ok || got != lib.Status() {
		t.Fatalf("idle catalog = %+v, ok = %v", got, ok)
	}
}

func TestCatalogQuotaBoundary(t *testing.T) {
	const ceiling int64 = 2 << 30
	if DefaultCatalogQuotaBytes != 128<<20 || MaxCatalogQuotaBytes != ceiling {
		t.Errorf("catalog limits = %d, %d", DefaultCatalogQuotaBytes, MaxCatalogQuotaBytes)
	}
	for _, size := range []int64{536870913, ceiling, ceiling + 1} {
		lib, err := OpenWithQuota(t.TempDir(), articleFixture(), size)
		if size > ceiling {
			if err == nil || lib != nil {
				t.Fatal("accepted quota above 2 GiB")
			}
		} else if err != nil || lib.Status().LimitBytes != size {
			t.Errorf("quota %d rejected: %v", size, err)
		}
	}
}

func TestCatalogPublishesOnlySummaries(t *testing.T) {
	dir := t.TempDir()
	source := articleFixture()
	lib, err := Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	r, err := lib.Add(t.Context(), []byte(videoNZB))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []*Library{lib, reopened} {
		release := l.Get(r.ID)
		if release == nil || l.List()[0] != release {
			t.Fatal("unstable catalog entry")
		}
		f := release.Files[0]
		for range 2 {
			if f.spans != nil || f.crypt != nil || f.Name != "test file.mkv" || f.Size != 10 {
				t.Fatal("catalog retained the payload layout or lost file metadata")
			}
			var buf [4]byte
			if n, err := l.ReadAt(t.Context(), f, buf[:], 4); err != nil || n != 4 || string(buf[:]) != "abcd" {
				t.Fatalf("cold or warm read %q: %v", buf, err)
			}
		}
	}
}

func TestCatalogRejectsChangedSelectionBeforeProvider(t *testing.T) {
	for _, change := range []string{"removed", "corrupt", "permissions", "symlink", "directory"} {
		t.Run(change, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "catalog")
			source := articleFixture()
			lib, err := Open(dir, source)
			if err != nil {
				t.Fatal(err)
			}
			r, err := lib.Add(t.Context(), []byte(videoNZB))
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, r.ID+".json")
			switch change {
			case "removed":
				err = os.Remove(path)
			case "corrupt":
				err = os.WriteFile(path, []byte("[]"), 0600)
			case "permissions":
				err = os.Chmod(path, 0644)
			case "symlink":
				if err = os.Rename(path, path+".other"); err == nil {
					err = os.Symlink(filepath.Base(path)+".other", path)
				}
			case "directory":
				if err := os.Rename(dir, dir+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				err = os.Link(filepath.Join(dir+".other", filepath.Base(path)), path)
			}
			if err != nil {
				t.Fatal(err)
			}
			if n, err := lib.ReadAt(t.Context(), r.Files[0], make([]byte, 1), 0); err == nil || n != 0 {
				t.Error("played an unverified manifest")
			}
			if err := lib.Recheck(t.Context(), r.ID); err == nil || len(source.checks) != 1 || len(source.calls) != 2 {
				t.Error("used an unverified manifest for provider requests")
			}
		})
	}
}
