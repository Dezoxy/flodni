package usenet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestCatalogBoundedPlaybackCache(t *testing.T) {
	source := articleFixture()
	l, err := Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	var files []*File
	for i := range 13 {
		nzb := strings.Replace(videoNZB, "test file.mkv", fmt.Sprintf("clip%d.mkv", i), 1)
		r, err := l.Add(t.Context(), []byte(nzb))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, r.Files[0])
	}
	for _, f := range files {
		if l.cachedFile(f) != nil {
			t.Fatal("admission populated the playback cache")
		}
		if _, err := l.resolveFile(t.Context(), f, false); err != nil {
			t.Fatal(err)
		}
	}
	if l.cachedFile(files[0]) != nil {
		t.Fatal("cache retained the thirteenth release")
	}
	for _, f := range files[1:] {
		if l.cachedFile(f) == nil {
			t.Fatal("cache evicted one of twelve active releases")
		}
	}
}

func TestCatalogConcurrentResolutionAndCancellation(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		l, err := Open(dir, articleFixture())
		if err != nil {
			t.Fatal(err)
		}
		r, err := l.Add(t.Context(), []byte(videoNZB))
		if err != nil {
			t.Fatal(err)
		}
		f := r.Files[0]
		// Hold both disk slots so the readers deterministically overlap.
		if cap(l.manifests.slots) != 2 {
			t.Fatal("unbounded manifest decoding")
		}
		for range 2 {
			l.manifests.slots <- struct{}{}
		}
		results := make(chan *File, 16)
		for range cap(results) {
			go func() {
				resolved, err := l.resolveFile(t.Context(), f, false)
				if err != nil {
					t.Error(err)
				}
				results <- resolved
			}()
		}
		synctest.Wait()
		if _, ok := l.TryStatus(); !ok || l.cachedFile(f) != nil {
			t.Fatal("blocked catalog or premature publication")
		}
		ctx, cancel := context.WithCancel(t.Context())
		canceled := make(chan error, 1)
		go func() {
			_, err := l.resolveFile(ctx, f, false)
			canceled <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter did not honor cancellation: %v", err)
		}
		<-l.manifests.slots
		<-l.manifests.slots
		first := <-results
		for i := 1; i < cap(results); i++ {
			if got := <-results; got == nil || got != first {
				t.Fatal("concurrent readers did not share one decoded selection")
			}
		}
		if l.cachedFile(f) != first || len(first.spans) == 0 || f.spans != nil {
			t.Fatal("cache did not preserve the published summary")
		}
	})
}

func TestCatalogCanceledOpenDoesNotEvictPlayback(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		l, err := Open(dir, articleFixture())
		if err != nil {
			t.Fatal(err)
		}
		r, err := l.Add(t.Context(), []byte(videoNZB))
		if err != nil {
			t.Fatal(err)
		}
		f := r.Files[0]
		original, err := l.resolveFile(t.Context(), f, false)
		if err != nil {
			t.Fatal(err)
		}
		for range cap(l.manifests.slots) {
			l.manifests.slots <- struct{}{}
		}
		ctx, cancel := context.WithCancel(t.Context())
		canceled := make(chan error, 1)
		go func() {
			_, err := l.PreparePlayback(ctx, f)
			canceled <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("loader did not honor cancellation: %v", err)
		}
		if l.cachedFile(f) != original {
			t.Error("canceled open evicted the active layout")
		}
		for range cap(l.manifests.slots) {
			<-l.manifests.slots
		}
	})
}

func TestCatalogOpenAfterRemovalDuringSharedLoad(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		l, err := Open(dir, articleFixture())
		if err != nil {
			t.Fatal(err)
		}
		r, err := l.Add(t.Context(), []byte(videoNZB))
		if err != nil {
			t.Fatal(err)
		}
		// Pause a cold load just after reading the bytes but before publishing.
		active := &manifestLoad{release: r, done: make(chan struct{})}
		l.manifests.loading[r] = active
		active.files, active.err = l.reopen(t.Context(), r, nil)
		if active.err != nil {
			t.Fatal(active.err)
		}
		if err := os.Remove(filepath.Join(dir, r.ID+".json")); err != nil {
			t.Fatal(err)
		}
		opened := make(chan error, 1)
		go func() {
			_, err := l.PreparePlayback(t.Context(), r.Files[0])
			opened <- err
		}()
		synctest.Wait()
		l.manifests.finish(active)
		if err := <-opened; !errors.Is(err, os.ErrNotExist) || l.cachedFile(r.Files[0]) != nil {
			t.Fatalf("new open reused the earlier selection after removal: %v", err)
		}
	})
}

func TestCatalogDuplicateChecksPublishedManifest(t *testing.T) {
	for _, change := range []string{"removed", "corrupt"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			l, err := Open(dir, articleFixture())
			if err != nil {
				t.Fatal(err)
			}
			r, err := l.Add(t.Context(), []byte(videoNZB))
			if err != nil {
				t.Fatal(err)
			}
			before := l.Status()
			path := filepath.Join(dir, r.ID+".json")
			if change == "removed" {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte("[]"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			again, err := l.Add(t.Context(), []byte(videoNZB))
			if again != nil || !errors.Is(err, ErrManifestConflict) || l.Status() != before || l.Get(r.ID) != r {
				t.Fatalf("duplicate acknowledged an unverified manifest or changed the catalog: %v", err)
			}
		})
	}
}

func TestCatalogDuplicateChecksOriginalSealedEnvelope(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenWithArchiveKey(dir, articleFixture(), DefaultCatalogQuotaBytes, syntheticWrappingKey(17))
	if err != nil {
		t.Fatal(err)
	}
	records, member := syntheticSealedRecords("fixture.mkv", 16)
	id, original, err := l.encodeManifest(records, member)
	if err != nil {
		t.Fatal(err)
	}
	r, committed, err := l.commit(t.Context(), id, original, mediaFiles(records, member))
	if err != nil || !committed {
		t.Fatalf("first commit: %v", err)
	}
	same, fresh, err := l.encodeManifest(records, member)
	if err != nil || same != id || string(fresh) == string(original) {
		t.Fatal("fixture did not reseal the same release")
	}
	if got, committed, err := l.commit(t.Context(), same, fresh, mediaFiles(records, member)); err != nil || committed || got != r {
		t.Fatalf("fresh nonce rejected a healthy duplicate: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), fresh, 0600); err != nil {
		t.Fatal(err)
	}
	if got, committed, err := l.commit(t.Context(), same, fresh, mediaFiles(records, member)); !errors.Is(err, ErrManifestConflict) || committed || got != nil {
		t.Fatalf("duplicate accepted replacement of the published envelope: %v", err)
	}
}

func TestCatalogDuplicateWaitsOutsideCatalogLock(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		l, err := Open(dir, articleFixture())
		if err != nil {
			t.Fatal(err)
		}
		r, err := l.Add(t.Context(), []byte(videoNZB))
		if err != nil {
			t.Fatal(err)
		}
		for range cap(l.manifests.slots) {
			l.manifests.slots <- struct{}{}
		}
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := l.Add(ctx, []byte(videoNZB))
			result <- err
		}()
		synctest.Wait()
		if _, ok := l.TryStatus(); !ok {
			t.Error("duplicate held the catalog lock while waiting for disk")
		}
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) || l.Get(r.ID) != r {
			t.Fatalf("interrupted duplicate: %v", err)
		}
		for range cap(l.manifests.slots) {
			<-l.manifests.slots
		}
	})
}

func TestCatalogPinnedFileSurvivesEvictionWithoutDiskSlots(t *testing.T) {
	l, err := Open(t.TempDir(), articleFixture())
	if err != nil {
		t.Fatal(err)
	}
	var summary, pinned *File
	for i := range manifestCacheEntries + 1 {
		nzb := strings.Replace(videoNZB, "test file.mkv", fmt.Sprintf("clip%d.mkv", i), 1)
		r, err := l.Add(t.Context(), []byte(nzb))
		if err != nil {
			t.Fatal(err)
		}
		file, err := l.PreparePlayback(t.Context(), r.Files[0])
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			summary, pinned = r.Files[0], file
		}
	}
	if l.cachedFile(summary) != nil || pinned.summary() != summary {
		t.Fatal("expected an evicted layout with its original published summary")
	}
	for range cap(l.manifests.slots) {
		l.manifests.slots <- struct{}{}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var buf [4]byte
	if n, err := l.ReadAt(ctx, pinned, buf[:], 4); err != nil || n != 4 || string(buf[:]) != "abcd" {
		t.Fatalf("pinned read waited for a disk slot or returned wrong data: %v %q", err, buf)
	}
	if l.cachedFile(pinned) != pinned || l.cachedFile(summary) != nil {
		t.Fatal("hint lookup lost the pin or repopulated the cache")
	}
}
