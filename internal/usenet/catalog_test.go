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
