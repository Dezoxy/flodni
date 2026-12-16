package usenet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type memoryWindowStore struct {
	entries map[[32]byte]verifiedBoundary
	loads   [][32]byte
	saves   int
}

func (s *memoryWindowStore) Load(_ context.Context, key [32]byte) (int64, []byte, bool) {
	s.loads = append(s.loads, key)
	b, ok := s.entries[key]
	return b.offset, b.data, ok
}

func (s *memoryWindowStore) Save(_ context.Context, key [32]byte, offset int64, data []byte) bool {
	s.saves++
	if s.entries == nil {
		s.entries = make(map[[32]byte]verifiedBoundary)
	}
	s.entries[key] = verifiedBoundary{offset: offset, data: data}
	return true
}

func openWindowLibrary(t *testing.T, dir string, source Fetcher, store WindowStore, archiveKey []byte) *Library {
	t.Helper()
	l, err := OpenWithArchiveKey(dir, source, DefaultCatalogQuotaBytes, archiveKey)
	if err != nil {
		t.Fatal(err)
	}
	l.SetWindowStore(store)
	return l
}

func requireWindowRead(t *testing.T, lib *Library, file *File, off int64, want []byte) {
	t.Helper()
	buf := make([]byte, len(want))
	n, err := lib.ReadAt(t.Context(), file, buf, off)
	if err != nil || n != len(want) || !bytes.Equal(buf, want) {
		t.Fatalf("read at %d: %d bytes, %v, equal=%t", off, n, err, bytes.Equal(buf, want))
	}
}

func TestWindowRetainsDirectEndpointsAfterCommit(t *testing.T) {
	dir := t.TempDir()
	source := articleFixture()
	store := &memoryWindowStore{}
	lib := openWindowLibrary(t, dir, source, store, nil)
	rel, err := lib.Add(t.Context(), []byte(videoNZB))
	if err != nil || rel == nil {
		t.Fatal(err)
	}
	if !slices.Equal(source.calls, []string{"a@example.invalid", "c@example.invalid"}) || len(source.checks) != 1 || len(source.checks[0]) != 3 || store.saves != 2 {
		t.Fatalf("unexpected fetches %v, checks %v or saves %d", source.calls, source.checks, store.saves)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, rel.ID+".json"))
	if err != nil || manifestID(manifest) != rel.ID {
		t.Fatal("window admission changed the clear manifest identity")
	}
	head, tail := source.articles["a@example.invalid"].Data, source.articles["c@example.invalid"].Data
	if again, err := lib.Add(t.Context(), []byte(videoNZB)); err != nil || again != rel || store.saves != 2 || len(source.checks) != 2 {
		t.Fatalf("reimport changed the existing cache or skipped availability: %v", err)
	}
	cold := &stubSource{}
	lib = openWindowLibrary(t, dir, cold, store, nil)
	file := lib.Get(rel.ID).Files[0]
	if file.windowKeys != rel.Files[0].windowKeys {
		t.Fatal("cache identity changed on restart")
	}
	requireWindowRead(t, lib, file, 0, head)
	requireWindowRead(t, lib, file, 8, tail)
	if len(cold.calls) != 0 || len(cold.checks) != 0 {
		t.Fatalf("cached playback touched the provider: %v %v", cold.calls, cold.checks)
	}
	if n, err := lib.ReadAt(t.Context(), file, make([]byte, 2), 3); n != 1 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("missing gap became available: %d, %v", n, err)
	}
	cold.articles = map[string]Article{"b@example.invalid": source.articles["b@example.invalid"]}
	cold.calls = nil
	requireWindowRead(t, lib, file, 0, slices.Concat(head, []byte("abcd"), tail))
	if !slices.Equal(cold.calls, []string{"b@example.invalid"}) {
		t.Fatalf("mixed cached/provider read fetched %v", cold.calls)
	}
	// A cache record with impossible geometry falls back to the normal fetcher.
	store.entries[file.windowKeys[windowTail]] = verifiedBoundary{offset: 7, data: []byte("no")}
	cold.articles["c@example.invalid"] = source.articles["c@example.invalid"]
	bad := cold.articles["c@example.invalid"]
	bad.Part = 2
	cold.articles["c@example.invalid"] = bad
	if _, err := lib.ReadAt(t.Context(), file, make([]byte, 2), 8); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("fallback ignored invalid fetched geometry: %v", err)
	}
	cold.articles["c@example.invalid"] = source.articles["c@example.invalid"]
	requireWindowRead(t, lib, file, 8, tail)
}

func TestWindowCaptureSkipsOverlapAndRejectedManifests(t *testing.T) {
	const oneNZB = `<nzb><file subject="test.mkv"><segments><segment bytes="10" number="1">a@test</segment></segments></file></nzb>`
	store := &memoryWindowStore{}
	source := &stubSource{articles: map[string]Article{"a@test": {Part: 1, Size: 4, Data: []byte("\x1a\x45\xdf\xa3")}}}
	dir := t.TempDir()
	lib := openWindowLibrary(t, dir, source, store, nil)
	source.check = func(context.Context, []string) error { return ErrUnsupported }
	if _, err := lib.Add(t.Context(), []byte(oneNZB)); !errors.Is(err, ErrUnsupported) || store.saves != 0 || lib.windowBytes.Load() != 0 {
		t.Fatalf("failed availability retained data: %v", err)
	}
	source.check = nil
	lib.limit = 1
	if _, err := lib.Add(t.Context(), []byte(oneNZB)); !errors.Is(err, ErrCatalogFull) || store.saves != 0 || lib.windowBytes.Load() != 0 {
		t.Fatalf("failed quota retained data: %v", err)
	}
	lib.limit = DefaultCatalogQuotaBytes
	// Replace the pinned directory before publication to make the manifest
	// commit itself fail after both Layout and STAT succeeded.
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir + "-old") })
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Add(t.Context(), []byte(oneNZB)); err == nil || store.saves != 0 || lib.windowBytes.Load() != 0 || len(lib.List()) != 0 {
		t.Fatalf("failed manifest commit retained data: %v", err)
	}
	lib = openWindowLibrary(t, dir, source, store, nil)
	release, err := lib.Add(t.Context(), []byte(oneNZB))
	if err != nil || store.saves != 1 || len(store.entries) != 1 {
		t.Fatalf("one article was duplicated: saves=%d error=%v", store.saves, err)
	}
	file := release.Files[0]
	requireWindowRead(t, lib, file, 2, source.articles["a@test"].Data[2:])
	if !slices.Equal(store.loads, [][32]byte{file.windowKeys[windowHead]}) {
		t.Fatalf("one article was loaded from multiple windows: %d loads", len(store.loads))
	}
}

func TestStoredArchiveWindowExcludesFramingAndIntermediateVolumes(t *testing.T) {
	video, volumes := fixtureVolumes()
	source, nzb := fixtureVolumeNZB(volumes)
	store := &memoryWindowStore{}
	lib := openWindowLibrary(t, t.TempDir(), source, store, nil)
	rel, err := lib.Add(t.Context(), nzb)
	if err != nil || store.saves != 2 || len(source.calls) != 6 {
		t.Fatalf("archive save count %d, body count %d, err %v", store.saves, len(source.calls), err)
	}
	file := rel.Files[0]
	head, tail := store.entries[file.windowKeys[windowHead]], store.entries[file.windowKeys[windowTail]]
	if head.offset != 0 || len(head.data) < 4 || tail.offset <= 2048 || tail.offset+int64(len(tail.data)) != int64(len(video)) ||
		!bytes.Equal(head.data, video[:len(head.data)]) || !bytes.Equal(tail.data, video[tail.offset:]) {
		t.Fatal("cache contains framing or an incorrect packed extent")
	}
	source.calls = nil
	requireWindowRead(t, lib, file, 0, video)
	if slices.Contains(source.calls, "1-1@test") || slices.Contains(source.calls, "3-5@test") || !slices.Contains(source.calls, "2-1@test") {
		t.Fatalf("full read bypassed head/tail or failed to fetch the middle: %v", source.calls)
	}
}

func TestStoredArchiveWindowSkipsFooterOnlyArticle(t *testing.T) {
	video, volumes := fixtureVolumes()
	const stride, lastSplit, footerSize = 256, 2048, 9
	payloadOffset := len(volumes[2]) - (len(video) - lastSplit) - footerSize
	video = video[:lastSplit+stride-payloadOffset]
	source, nzb := fixtureVolumeNZB(rar4FixtureVolumes("fixture.mkv", video, 1024, lastSplit))
	store := &memoryWindowStore{}
	lib := openWindowLibrary(t, t.TempDir(), source, store, nil)
	rel, err := lib.Add(t.Context(), nzb)
	if err != nil || store.saves != 1 || !slices.Contains(source.calls, "3-2@test") {
		t.Fatalf("footer-only tail: saves=%d calls=%v err=%v", store.saves, source.calls, err)
	}
	file := rel.Files[0]
	if _, present := store.entries[file.windowKeys[windowTail]]; present {
		t.Fatal("footer-only article became an offline media tail")
	}
	requireWindowRead(t, lib, file, int64(len(video)-31), video[len(video)-31:])
}

func TestWindowReadsSkipDiskAwayFromEitherEdge(t *testing.T) {
	middle := make([]byte, MaxWindowBytes)
	const size = 3 * MaxWindowBytes
	source := &stubSource{articles: map[string]Article{"middle@test": {
		Size: size, Part: 2, Total: 3, Begin: MaxWindowBytes, Data: middle,
	}}}
	store := &memoryWindowStore{}
	lib := openWindowLibrary(t, t.TempDir(), source, store, nil)
	file := &File{Size: size, spans: []span{{
		Size: size, Length: size, Stride: MaxWindowBytes, IDs: []string{"head@test", "middle@test", "tail@test"},
	}}}
	requireWindowRead(t, lib, file, MaxWindowBytes+17, middle[:32])
	if len(store.loads) != 0 || !slices.Equal(source.calls, []string{"middle@test"}) {
		t.Fatalf("uncached middle read did unnecessary work: %d loads; %v", len(store.loads), source.calls)
	}
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := lib.ReadAt(canceled, file, make([]byte, 16), 0); !errors.Is(err, context.Canceled) || len(store.loads) != 0 {
		t.Fatalf("canceled read looked up a window: %v", err)
	}
}

func TestEncryptedArchiveWindowsUseOriginalCiphertext(t *testing.T) {
	video := taggedArchiveVideo(".mkv")
	volumes, member := rar5EncryptedTestVolumes(t, video, true)
	ciphertext := sealRARTestBytes(t, member, video)
	source, raw := fixtureVolumeNZBWithStride(volumes, 1024)
	nzb := []byte(strings.Replace(passwordTagged(string(raw)), ignoredPassword, rarTestPassword, 1))
	wrappingKey := syntheticWrappingKey(20)
	dir := t.TempDir()
	store := &memoryWindowStore{}
	lib := openWindowLibrary(t, dir, source, store, wrappingKey)
	rel, err := lib.Add(t.Context(), nzb)
	if err != nil || store.saves != 2 {
		t.Fatalf("sealed admission saves=%d, error=%v", store.saves, err)
	}
	file := rel.Files[0]
	head, tail := store.entries[file.windowKeys[windowHead]], store.entries[file.windowKeys[windowTail]]
	if head.offset != 0 || len(head.data) != 701 || tail.offset+int64(len(tail.data)) != int64(len(ciphertext)) ||
		!bytes.Equal(head.data, ciphertext[:701]) || !bytes.Equal(tail.data, ciphertext[tail.offset:]) {
		t.Fatal("encrypted cache did not retain the original packed ciphertext and CBC padding")
	}
	coldSource := &stubSource{}
	for _, key := range [][]byte{nil, syntheticWrappingKey(21)} {
		locked := openWindowLibrary(t, dir, coldSource, store, key)
		if locked.Get(rel.ID) != nil || locked.Status().Locked != 1 || len(store.loads) != 0 {
			t.Fatal("cache exposed sealed contents without the original key")
		}
	}
	lib = openWindowLibrary(t, dir, coldSource, store, wrappingKey)
	file = lib.Get(rel.ID).Files[0]
	requireWindowRead(t, lib, file, 19, video[19:36])
	requireWindowRead(t, lib, file, int64(len(video)-31), video[len(video)-31:])
	if len(coldSource.calls) != 0 {
		t.Fatalf("retained ciphertext seeks fetched %v", coldSource.calls)
	}
	// Seeking at the start of the tail requires a predecessor that was not
	// retained. Mixing provider and disk must preserve CBC across that seam.
	coldSource.articles = source.articles
	from := (tail.offset + 15) &^ 15
	requireWindowRead(t, lib, file, from, video[from:from+32])
	if len(coldSource.calls) != 1 {
		t.Fatalf("expected only the uncached CBC predecessor, fetched %v", coldSource.calls)
	}
	manifest, err := os.ReadFile(filepath.Join(dir, rel.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	other := &File{}
	setWindowKeys([]*File{other}, sha256.Sum256(manifest))
	if file.windowKeys != other.windowKeys || file.windowKeys[windowHead] == file.windowKeys[windowTail] {
		t.Fatal("sealed cache identity did not bind the persisted envelope and side")
	}
}

type stalledWindowStore struct {
	memoryWindowStore
	started chan struct{}
	unblock chan struct{}
}

func (s *stalledWindowStore) Save(context.Context, [32]byte, int64, []byte) bool {
	close(s.started)
	<-s.unblock
	return false
}

func TestWindowSaveTimeoutAndAggregateCaptureLimit(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		store := &stalledWindowStore{started: make(chan struct{}), unblock: make(chan struct{})}
		lib := openWindowLibrary(t, dir, articleFixture(), store, nil)
		defer close(store.unblock)
		start := time.Now()
		rel, err := lib.Add(t.Context(), []byte(videoNZB))
		if err != nil || lib.Get(rel.ID) == nil || time.Since(start) != windowSaveTimeout {
			t.Fatalf("stalled cache did not leave admission available on time: %v", err)
		}
		<-store.started
		const held = 6
		if lib.windowBytes.Load() != held {
			t.Fatalf("stalled store lost its reservation: %d", lib.windowBytes.Load())
		}
		data := make([]byte, MaxWindowBytes)
		var captures [12]capturedWindows
		var workers sync.WaitGroup
		for i := range captures {
			workers.Go(func() {
				captures[i] = capturedWindows{library: lib, files: make([]verifiedBoundaries, 1)}
				captures[i].retain(0, windowHead, verifiedBoundary{data: data})
			})
		}
		workers.Wait()
		if want := int64(windowCaptureLimit - MaxWindowBytes + held); lib.windowBytes.Load() != want {
			t.Fatalf("capture across concurrent imports got %d bytes, want %d", lib.windowBytes.Load(), want)
		}
		for i := range captures {
			captures[i].release()
		}
		if lib.windowBytes.Load() != held {
			t.Fatal("cache captures lost the original reservation")
		}
	})
}
