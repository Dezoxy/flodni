package rolling

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var testKey = Key{Path: "synthetic-path", Hash: "synthetic-hash", Generation: 1, File: 2, Size: 2 << 30}

func verified(_ Key, off int64, dst []byte) bool {
	for i := range dst {
		dst[i] = byte(off + int64(i))
	}
	return true
}

func newStoreDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".rolling-new"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func testStore(t *testing.T, dir string, verify func(Key, int64, []byte) bool) *Store {
	t.Helper()
	s, err := openTestDir(dir, verify)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	s.free = func(int) int64 { return floorBytes + chunkBytes }
	return s
}

func drain(t *testing.T, s *Store) Stats {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := s.Stats()
		if st.PendingBytes == 0 {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("writer did not drain: %+v", st)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCoverageAndIntegrity(t *testing.T) {
	dir := newStoreDir(t)
	s := testStore(t, dir, verified)
	k := testKey
	const start = 17
	const end = start + chunkBytes + 53
	s.Offer(k, start, end)
	st := drain(t, s)
	if st.SavedBytes != end-start || st.UsedBytes != end-start || st.WrittenBytes24h != end-start {
		t.Fatal(st)
	}
	s.Offer(k, start, end)
	if st = drain(t, s); st.SkippedBytes != end-start {
		t.Fatal(st)
	}
	if s.CoveredRun(k, start+3, end+1) != end-start-3 || s.CoveredRun(k, start, start+7) != 7 || s.CoveredRun(k, 0, end) != 0 {
		t.Fatal("incorrect coverage")
	}
	for _, other := range []Key{
		{Path: "different", Hash: k.Hash, Generation: 1, File: 2, Size: k.Size},
		{Path: k.Path, Hash: "different", Generation: 1, File: 2, Size: k.Size},
		{Path: k.Path, Hash: k.Hash, Generation: 2, File: 2, Size: k.Size},
		{Path: k.Path, Hash: k.Hash, Generation: 1, File: 3, Size: k.Size},
		{Path: k.Path, Hash: k.Hash, Generation: 1, File: 2, Size: k.Size + 1},
	} {
		if s.ReadAt(other, start, make([]byte, 1)) {
			t.Fatal("cross-identity hit")
		}
	}
	off := int64(end - 100)
	got, want := make([]byte, 100), make([]byte, 100)
	verified(k, off, want)
	if !s.ReadAt(k, off, got) || !bytes.Equal(got, want) || s.ReadAt(k, off+1, got) || s.ReadAt(k, -1, got) || s.ReadAt(k, k.Size-1, got) {
		t.Fatal("exact hit contract")
	}
	if s.Stats().HitsBytes != 100 || s.Stats().Misses != 8 {
		t.Fatal(s.Stats())
	}
	// Corrupt an unrequested byte in the same integrity block.
	s.mu.Lock()
	f := s.chunks[k][0].file
	s.mu.Unlock()
	if _, err := f.WriteAt([]byte{0}, 0); err != nil {
		t.Fatal(err)
	}
	if s.ReadAt(k, start+1, got) || s.CoveredRun(k, start, end) != 0 || s.Stats().Errors != 1 {
		t.Fatal(s.Stats())
	}
	s.Trim(k, end-1)
	if s.CoveredRun(k, end-1, end) != 1 {
		t.Fatal("partial chunk lost")
	}
	s.Trim(k, end)
	if s.CoveredRun(k, end-1, end) != 0 || s.Stats().UsedBytes != 0 {
		t.Fatal(s.Stats())
	}
}

func TestForgetAndTrimCancelPending(t *testing.T) {
	for _, forget := range []bool{false, true} {
		started, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		s := testStore(t, newStoreDir(t), func(k Key, off int64, dst []byte) bool {
			once.Do(func() { close(started); <-release })
			return verified(k, off, dst)
		})
		k := testKey
		s.Offer(k, 0, 9)
		<-started
		s.Offer(k, 9, 21)
		if s.Stats().PendingBytes != 21 || s.CoveredRun(k, 0, 21) != 0 {
			close(release)
			t.Fatal(s.Stats())
		}
		if forget {
			s.Forget(k)
		} else {
			s.Trim(k, 21)
		}
		close(release)
		if st := drain(t, s); st.UsedBytes != 0 || st.SavedBytes != 0 || st.WrittenBytes24h != 0 {
			t.Fatal(st)
		}
		s.Offer(k, 0, 21)
		if st := drain(t, s); st.UsedBytes != 21 {
			t.Fatal(st)
		}
		s.Forget(k)
		if s.ReadAt(k, 1, make([]byte, 1)) || s.Stats().UsedBytes != 0 {
			t.Fatal(s.Stats())
		}
	}
}

func TestLimitsAndUnverified(t *testing.T) {
	k := testKey
	s := testStore(t, newStoreDir(t), func(k Key, off int64, dst []byte) bool { return false })
	s.Offer(k, 0, 16)
	if st := drain(t, s); st.SkippedBytes != 16 || st.WrittenBytes24h != 0 || st.UsedBytes != 0 {
		t.Fatal(st)
	}
	if !admit(4<<30-1, 1<<30-1, 16<<30-1, 1) || admit(4<<30, 0, 0, 1) || admit(0, 1<<30, 0, 1) || admit(0, 0, 16<<30, 1) {
		t.Fatal("quota boundary")
	}
	for _, free := range []int64{-1, floorBytes + 4095, floorBytes + 4096} {
		s := testStore(t, newStoreDir(t), verified)
		s.free = func(int) int64 { return free }
		s.Offer(k, 0, 4096)
		st := drain(t, s)
		if (st.SavedBytes == 4096) != (free == floorBytes+4096) {
			t.Fatal(st)
		}
	}
}

func TestLedgerRestartAndPrivacy(t *testing.T) {
	dir := newStoreDir(t)
	s := testStore(t, dir, verified)
	k := testKey
	s.Offer(k, 0, 1234)
	drain(t, s)
	if _, err := openTestDir(dir, verified); err == nil {
		t.Fatal("concurrent writer")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = testStore(t, dir, verified)
	if st := s.Stats(); st.UsedBytes != 0 || st.WrittenBytes24h != 1234 {
		t.Fatal(st)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, budgetDir, budgetName)
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte(k.Path)) || bytes.Contains(data, []byte(k.Hash)) {
		t.Fatal("missing or identifying ledger", err)
	}
	data[len(data)/2] ^= 1
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openTestDir(dir, verified); err == nil {
		t.Fatal("accepted corrupt ledger")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := openTestDir(dir, verified); err == nil {
		t.Fatal("reset missing ledger")
	}
}

func TestBudgetWindow(t *testing.T) {
	var b budget
	const hour = 1000
	b.charge(hour, 16<<30)
	if b.used(hour+24) != 16<<30 || b.used(hour+25) != 0 {
		t.Fatal("hour bins prematurely expired or never released")
	}
}

func TestUnsafeDirectory(t *testing.T) {
	dir := newStoreDir(t)
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := openTestDir(dir, verified); err == nil {
		t.Fatal("public directory")
	}
}

func openTestDir(path string, verify func(Key, int64, []byte) bool) (*Store, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return OpenPinned(f, verify)
}

func TestQueueDoesNotWaitOrRetainPayload(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	s := testStore(t, newStoreDir(t), func(Key, int64, []byte) bool {
		close(started)
		<-release
		return false
	})
	s.Offer(testKey, 0, testKey.Size)
	<-started
	st := s.Stats()
	s.Forget(testKey)
	close(release)
	if st.PendingBytes != maxPending*chunkBytes || st.PendingBytes+st.SkippedBytes != testKey.Size {
		t.Fatal(st)
	}
	if st = drain(t, s); st.SkippedBytes != testKey.Size || s.Bytes(testKey) != 0 {
		t.Fatal(st)
	}
	s.mu.Lock()
	s.Offer(testKey, 0, 9)
	s.mu.Unlock()
	if s.Stats().SkippedBytes != testKey.Size+9 {
		t.Fatal("busy callback was not dropped")
	}
}

func TestCrashReservationSurvivesRestart(t *testing.T) {
	dir := newStoreDir(t)
	s := testStore(t, dir, verified)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Model a crash after a durable reservation and before its final accounting.
	var b budget
	now := currentHour()
	b.charge(now, DailyBytes-chunkBytes)
	b.InFlight = chunkBytes
	if err := os.WriteFile(filepath.Join(dir, budgetDir, budgetName), b.encode(), 0600); err != nil {
		t.Fatal(err)
	}
	s = testStore(t, dir, verified)
	s.Offer(testKey, 0, 1)
	if st := drain(t, s); st.SkippedBytes != 1 || st.WrittenBytes24h != DailyBytes {
		t.Fatal(st)
	}
	if _, ok := decodeBudget(b.encode(), now-1); ok {
		t.Fatal("clock rollback accepted")
	}
	b.InFlight++
	if _, ok := decodeBudget(b.encode(), now); ok {
		t.Fatal("impossible reservation accepted")
	}
	b.InFlight = 1
	b.charge(now, chunkBytes)
	if _, ok := decodeBudget(b.encode(), now); ok {
		t.Fatal("over-budget reservation accepted")
	}
}

func TestChangedHistoryStopsWrites(t *testing.T) {
	for _, change := range []string{"ledger", "directory", "witness"} {
		dir := newStoreDir(t)
		s := testStore(t, dir, verified)
		s.Offer(testKey, 10, 13)
		if st := drain(t, s); st.UsedBytes != 3 || st.WritesBlocked {
			t.Fatal(st)
		}
		hist := filepath.Join(dir, budgetDir)
		switch change {
		case "witness":
			path := filepath.Join(dir, budgetWitness)
			if err := os.Rename(path, path+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
		case "directory":
			if err := os.Rename(hist, hist+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(hist, 0700); err != nil {
				t.Fatal(err)
			}
		case "ledger":
			if err := os.WriteFile(filepath.Join(hist, budgetName), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		s.Offer(testKey, 0, 7)
		if st := drain(t, s); st.Errors != 1 || st.WrittenBytes24h != 3 || st.UsedBytes != 3 || !st.WritesBlocked {
			t.Fatal(st)
		}
		s.Offer(testKey, 13, 16)
		dst := make([]byte, 3)
		if !s.ReadAt(testKey, 10, dst) || !bytes.Equal(dst, []byte{10, 11, 12}) {
			t.Fatal("ledger failure disabled existing reads")
		}
		if st := s.Stats(); !st.WritesBlocked || st.SkippedBytes != 10 || st.HitsBytes != 3 || st.Errors != 1 {
			t.Fatal(st)
		}
	}
}

func TestConcurrentReadAndRetire(t *testing.T) {
	dir := newStoreDir(t)
	s := testStore(t, dir, verified)
	k := testKey
	const n = blockBytes * 3
	s.Offer(k, 0, n)
	drain(t, s)
	if s.Bytes(k) != n {
		t.Fatal("missing publication")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 2 || entries[0].Name() != budgetDir || entries[1].Name() != ".rolling-initialized" {
		t.Fatal("named payload", err)
	}
	var wg sync.WaitGroup
	ready := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-ready
			data := make([]byte, n)
			want := make([]byte, n)
			verified(k, 0, want)
			for range 10 {
				if s.ReadAt(k, 0, data) && !bytes.Equal(data, want) {
					t.Error("wrong bytes returned")
				}
				s.Trim(k, 1)
				s.Offer(k, 0, n)
			}
		})
	}
	close(ready)
	s.Forget(k)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if s.Bytes(k) != 0 || s.Stats().PendingBytes != 0 {
		t.Fatal("close did not drain")
	}
}

func TestAliasQuotaIncludesPendingPublishedAndRetiring(t *testing.T) {
	// Model a nearly full file with metadata alone. No worker consumes jobs.
	original := testKey
	original.Hash = "abcdef0123456789abcdef0123456789abcdef01"
	alias := original
	alias.Path = "second-path"
	alias.Generation++
	alias.Hash = "ABCDEF0123456789ABCDEF0123456789ABCDEF01"
	published := &chunk{key: original, end: FileBytes - 2, file: &os.File{}}
	s := &Store{
		chunks: map[Key][]*chunk{original: {published}},
		jobs:   make(chan *chunk, maxChunks), count: 1, reserved: FileBytes - 2,
		stats: Stats{UsedBytes: FileBytes - 2},
	}
	if s.CoveredRun(alias, 0, 1) != 0 || s.ReadAt(alias, 0, make([]byte, 1)) {
		t.Fatal("alias could read the original path")
	}
	s.Offer(original, FileBytes-2, FileBytes-1)
	s.Offer(alias, 0, 1)
	if s.Stats().PendingBytes != 2 {
		t.Fatal("last byte within shared limit was rejected")
	}
	s.Offer(alias, 1, 2)
	s.Forget(original)
	s.Offer(alias, 2, 3)
	if st := s.Stats(); st.SkippedBytes != 2 || st.PendingBytes != 2 || s.reserved != FileBytes {
		t.Fatalf("alias exceeded the file limit before retirement completed: %+v", st)
	}
	other := alias
	other.File++
	s.Offer(other, 0, 1)
	other = alias
	other.Hash = "different"
	s.Offer(other, 0, 1)
	if s.Stats().PendingBytes != 4 {
		t.Fatal("unrelated torrents or file indexes shared quota")
	}
	s.remove(published)
	s.Offer(alias, 3, 4)
	if s.Stats().PendingBytes != 5 {
		t.Fatal("quota held after retirement")
	}
}

func TestLostWriteHistoryCannotReinitialize(t *testing.T) {
	for _, names := range [][]string{{budgetDir}, {budgetWitness}, {budgetDir, budgetWitness}} {
		t.Run(strings.Join(names, "+"), func(t *testing.T) {
			dir := newStoreDir(t)
			s := testStore(t, dir, verified)
			s.Offer(testKey, 0, 9)
			if st := drain(t, s); st.WrittenBytes24h != 9 {
				t.Fatal(st)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			for _, name := range names {
				path := filepath.Join(dir, name)
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
			}
			expectOpenFailure(t, dir)
			for _, name := range names {
				path := filepath.Join(dir, name)
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatal("missing history silently recreated", err)
				}
				if err := os.Rename(path+".old", path); err != nil {
					t.Fatal(err)
				}
			}
			if st := testStore(t, dir, verified).Stats(); st.WrittenBytes24h != 9 {
				t.Fatal(st)
			}
		})
	}
}

func expectOpenFailure(t *testing.T, dir string) {
	t.Helper()
	if s, err := openTestDir(dir, verified); err == nil {
		st := s.Stats()
		_ = s.Close()
		t.Fatalf("opened uncertain store, charged %d bytes", st.WrittenBytes24h)
	}
}

func TestBudgetOpenRejectsUncertainState(t *testing.T) {
	empty := func(path string) error { return os.WriteFile(path, nil, 0600) }
	dangling := func(path string) error { return os.Symlink("missing", path) }
	for _, tc := range []struct {
		name, path string
		change     func(string) error
	}{
		{"stale reservation", ".rolling-budget/writes.tmp", empty},
		{"dangling reservation", ".rolling-budget/writes.tmp", dangling},
		{"directory reservation", ".rolling-budget/writes.tmp", func(path string) error { return os.Mkdir(path, 0700) }},
		{"duplicate provisioning", ".rolling-new", empty},
		{"dangling fresh token", ".rolling-new", dangling},
		{"readable directory", budgetDir, func(path string) error { return os.Chmod(path, 0755) }},
		{"readable ledger", ".rolling-budget/writes", func(path string) error { return os.Chmod(path, 0644) }},
		{"readable witness", budgetWitness, func(path string) error { return os.Chmod(path, 0644) }},
		{"linked witness", budgetWitness, func(path string) error { return os.Link(path, path+".link") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newStoreDir(t)
			s := testStore(t, dir, verified)
			if err := tc.change(filepath.Join(dir, tc.path)); err != nil {
				t.Fatal(err)
			}
			s.Offer(testKey, 0, 7)
			if st := drain(t, s); !st.WritesBlocked || st.UsedBytes != 0 || st.WrittenBytes24h != 0 {
				t.Error(st)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			expectOpenFailure(t, dir)
		})
	}
}

func TestInvalidFreshMarker(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, string) error
	}{
		{"missing", func(_ *testing.T, path string) error { return os.Remove(path) }},
		{"nonempty", func(_ *testing.T, path string) error { return os.WriteFile(path, []byte("x"), 0600) }},
		{"readable", func(_ *testing.T, path string) error { return os.Chmod(path, 0644) }},
		{"hard link", func(_ *testing.T, path string) error { return os.Link(path, path+".link") }},
		{"symlink", func(_ *testing.T, path string) error {
			if err := os.Rename(path, path+".target"); err != nil {
				return err
			}
			return os.Symlink(path+".target", path)
		}},
		{"wrong owner", func(t *testing.T, path string) error {
			if os.Geteuid() != 0 {
				t.Skip("chown requires root")
			}
			return os.Chown(path, 1, -1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newStoreDir(t)
			if err := tc.change(t, filepath.Join(dir, ".rolling-new")); err != nil {
				t.Fatal(err)
			}
			expectOpenFailure(t, dir)
			for _, name := range []string{budgetDir, budgetWitness} {
				if _, err := os.Lstat(filepath.Join(dir, name)); !os.IsNotExist(err) {
					t.Fatal("unexpected initialization", name, err)
				}
			}
		})
	}
}

func TestConcurrentFirstOpenConsumesMarkerOnce(t *testing.T) {
	dir := newStoreDir(t)
	path := filepath.Join(dir, ".rolling-new")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var stores [8]*Store
	start := make(chan struct{})
	for i := range stores {
		wg.Go(func() {
			<-start
			stores[i], _ = openTestDir(dir, verified)
		})
	}
	close(start)
	wg.Wait()
	opened := 0
	for _, s := range stores {
		if s != nil {
			opened++
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		}
	}
	if opened != 1 {
		t.Fatalf("opened %d stores", opened)
	}
	witness, err := os.Stat(filepath.Join(dir, budgetWitness))
	if err != nil || !os.SameFile(before, witness) {
		t.Fatal("fresh token was not renamed", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("fresh token remained", err)
	}
}

func TestInterruptedInitializationPreservesWitness(t *testing.T) {
	dir := newStoreDir(t)
	fresh := filepath.Join(dir, ".rolling-new")
	witness := filepath.Join(dir, budgetWitness)
	if err := os.Rename(fresh, witness); err != nil {
		t.Fatal(err)
	}
	expectOpenFailure(t, dir)
	before, err := os.Stat(witness)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fresh, nil, 0600); err != nil {
		t.Fatal(err)
	}
	expectOpenFailure(t, dir)
	if after, err := os.Stat(witness); err != nil || !os.SameFile(before, after) {
		t.Fatal("overwrote witness", err)
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Fatal("removed fresh marker", err)
	}
	if err := os.Mkdir(filepath.Join(dir, budgetDir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(fresh, fresh+".old"); err != nil {
		t.Fatal(err)
	}
	expectOpenFailure(t, dir)
}
