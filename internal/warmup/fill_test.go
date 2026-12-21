package warmup

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Dezoxy fork: the fill primitive (Readiness step 2), tested against a fake swarm.

// fakeSwarm is a torrent in memory. Pieces in arrive come from peers, but only after a
// reader asked for them (RequestPieces) and then read (TailFetch), as in the engine;
// pieces in have are verified already; the rest never arrive. A read of an unverified
// piece returns garbage, as the engine returns bytes before they are hashed.
type fakeSwarm struct {
	mu       sync.Mutex
	data     []byte
	pieceLen int64
	have     map[int]bool
	arrive   map[int]bool
	asked    map[int]bool
	fetches  int
	// slow: an asked piece needs two reads to complete. dropAsked: a read clears the
	// request on the pieces it leaves incomplete, as closing the engine's reader does.
	slow, dropAsked bool
	progress        map[int]int
	requests        [][2]int64 // off, n of every RequestPieces

	onRequest func(call int) // runs before the call is recorded as done
}

func newSwarm(size int64) *fakeSwarm {
	s := &fakeSwarm{data: make([]byte, size), pieceLen: mb, have: map[int]bool{}, arrive: map[int]bool{}, asked: map[int]bool{}, progress: map[int]int{}}
	rand.New(rand.NewSource(1)).Read(s.data)
	return s
}

func (s *fakeSwarm) span(off, n int64) (first, last int) {
	return int(off / s.pieceLen), int((off + n - 1) / s.pieceLen)
}

// allArrive makes every piece come from peers.
func (s *fakeSwarm) allArrive() *fakeSwarm {
	for i := 0; i < len(s.data)/int(s.pieceLen)+1; i++ {
		s.arrive[i] = true
	}
	return s
}

func (s *fakeSwarm) verified(off, n int64) bool {
	f, l := s.span(off, n)
	for i := f; i <= l; i++ {
		if !s.have[i] {
			return false
		}
	}
	return true
}

func (s *fakeSwarm) request(off, n int64) {
	s.mu.Lock()
	call := len(s.requests) + 1
	hook := s.onRequest
	s.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, [2]int64{off, n})
	f, l := s.span(off, n)
	for i := f; i <= l; i++ {
		s.asked[i] = true
	}
}

func (s *fakeSwarm) fetch(off int64, buf []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetches++
	n := int64(len(buf))
	if off+n > int64(len(s.data)) {
		n = int64(len(s.data)) - off
	}
	if n <= 0 {
		return 0, nil
	}
	f, l := s.span(off, n)
	for i := f; i <= l; i++ {
		if s.asked[i] && s.arrive[i] {
			s.progress[i]++
			if !s.slow || s.progress[i] >= 2 {
				s.have[i] = true
			}
		}
	}
	if s.dropAsked {
		defer func() {
			for i := f; i <= l; i++ {
				if !s.have[i] {
					delete(s.asked, i)
				}
			}
		}()
	}
	copy(buf, s.data[off:off+n])
	for i := f; i <= l; i++ {
		if !s.have[i] { // garbage for the unverified piece
			lo, hi := int64(i)*s.pieceLen-off, int64(i+1)*s.pieceLen-off
			if lo < 0 {
				lo = 0
			}
			if hi > n {
				hi = n
			}
			for j := lo; j < hi; j++ {
				buf[j] = 0xEE
			}
		}
	}
	return int(n), nil
}

func (s *fakeSwarm) count(off, n int64) (verified, total int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, l := s.span(off, n)
	for i := f; i <= l; i++ {
		total++
		if s.have[i] {
			verified++
		}
	}
	return
}

func (s *fakeSwarm) fetchCount() int { s.mu.Lock(); defer s.mu.Unlock(); return s.fetches }
func (s *fakeSwarm) requestCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

const fillFile = 32 * mb // the file under test: 9 MiB head window, 5 MiB tail window

// fillEnv is an evicting cache with the windows of fillFile and the fake swarm wired in.
func fillEnv(t *testing.T, s *fakeSwarm) *DiskWarmupCache {
	t.Helper()
	d := evictEnv(t)
	oldPoll, oldChunk, oldFile := verifyPollInterval, fillChunkTimeout, fillFileTimeout
	oldReq, oldPieces, oldState := RequestPieces, PiecesVerified, OnWarmupStateChange
	t.Cleanup(func() {
		verifyPollInterval, fillChunkTimeout, fillFileTimeout = oldPoll, oldChunk, oldFile
		RequestPieces, PiecesVerified, OnWarmupStateChange = oldReq, oldPieces, oldState
	})
	FileSize, TailWarmupSize = 9*mb, 5*mb
	verifyPollInterval, fillChunkTimeout, fillFileTimeout = time.Millisecond, 2*time.Second, 10*time.Second
	RangeVerified = func(_ string, _ int, off, n int64) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.verified(off, n)
	}
	ReadVerified = func(_ string, _ int, off int64, buf []byte) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.verified(off, int64(len(buf))) && copy(buf, s.data[off:]) == len(buf)
	}
	RequestPieces = func(_ string, _ int, off, n int64) { s.request(off, n) }
	TailFetch = func(_ string, _ int, off int64, buf []byte) (int, error) { return s.fetch(off, buf) }
	PiecesVerified = func(_ string, _ int, off, n int64) (int, int) { return s.count(off, n) }
	OnWarmupStateChange = func(string, int, bool) { t.Error("a fill must not fire OnWarmupStateChange") }
	return d
}

var fillKey = FileKey{"fill", 1}

func fillReq() FillRequest {
	return FillRequest{Key: fillKey, FileSize: fillFile, Policy: EvictNeverPlayed}
}

// onDisk returns the head file and the covered tail bytes of fillKey.
func onDisk(t *testing.T, d *DiskWarmupCache) (head []byte) {
	t.Helper()
	b, err := os.ReadFile(d.filePath(fillKey.Hash, fillKey.FileIdx))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return b
}

func readTailWindow(t *testing.T, d *DiskWarmupCache) []byte {
	t.Helper()
	buf := make([]byte, TailWarmupSize)
	n, _ := d.ReadTail(fillKey.Hash, fillKey.FileIdx, buf, fillFile-TailWarmupSize, fillFile)
	return buf[:n]
}

func TestFillWritesBothWindowsFromTheSwarm(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	res, err := d.FillWindows(fillReq())
	if err != nil {
		t.Fatal(err)
	}
	if res.HeadBytes != 9*mb || res.TailBytes != 5*mb || res.AlreadyWarm || res.Evicted != 0 {
		t.Fatalf("result = %+v", res)
	}
	if res.DeliveredPieces != 14 {
		t.Fatalf("delivered %d pieces, want 14 (9 head + 5 tail)", res.DeliveredPieces)
	}
	if !bytes.Equal(onDisk(t, d), s.data[:9*mb]) {
		t.Fatal("head bytes differ from the torrent")
	}
	if !d.TailReady(fillKey.Hash, fillKey.FileIdx) || !bytes.Equal(readTailWindow(t, d), s.data[fillFile-5*mb:]) {
		t.Fatal("tail missing or differs from the torrent")
	}
	// 4+4+1 MiB of head and 4+1 MiB of tail: five requests, none beyond a chunk.
	if got := s.requestCount(); got != 5 {
		t.Fatalf("%d piece requests, want 5", got)
	}
	for _, r := range s.requests {
		if r[1] > fillChunk {
			t.Fatalf("request of %d bytes: a window must never be asked for whole", r[1])
		}
	}
}

func TestFillSkipsAWarmFile(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	if _, err := d.FillWindows(fillReq()); err != nil {
		t.Fatal(err)
	}
	fetches, reqs := s.fetchCount(), s.requestCount()
	res, err := d.FillWindows(fillReq())
	if err != nil || !res.AlreadyWarm || res.HeadBytes != 0 || res.TailBytes != 0 || res.DeliveredPieces != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if s.fetchCount() != fetches || s.requestCount() != reqs {
		t.Fatal("a warm file was fetched again")
	}
}

func TestFillOfAnAlreadyVerifiedTorrentDeliversNothing(t *testing.T) {
	s := newSwarm(fillFile) // every piece held: nothing arrives from peers
	for i := 0; i < 32; i++ {
		s.have[i] = true
	}
	d := fillEnv(t, s)
	// A responsive reader can still have a pre-repair copy. A fill of
	// completed pieces must use the current RAM contents directly.
	TailFetch = func(_ string, _ int, _ int64, dst []byte) (int, error) {
		clear(dst)
		return len(dst), nil
	}
	res, err := d.FillWindows(fillReq())
	if err != nil {
		t.Fatal(err)
	}
	if got := s.requestCount(); got != 0 {
		t.Fatalf("%d piece requests for chunks that already verified: a request raises a priority nothing clears", got)
	}
	if res.DeliveredPieces != 0 {
		t.Fatalf("delivered %d, want 0: RAM-held pieces are not swarm delivery", res.DeliveredPieces)
	}
	if res.HeadBytes != 9*mb || res.TailBytes != 5*mb || !bytes.Equal(readTailWindow(t, d), s.data[fillFile-5*mb:]) ||
		!bytes.Equal(onDisk(t, d), s.data[:9*mb]) {
		t.Fatalf("windows not written: %+v", res)
	}
}

func TestFillCountsOnlyThePiecesThatArrived(t *testing.T) {
	s := newSwarm(fillFile)
	for i := 0; i < 32; i++ {
		s.have[i] = true
	}
	// Three head pieces and one tail piece were not held and come from peers.
	for _, i := range []int{1, 5, 8, 29} {
		s.have[i] = false
		s.arrive[i] = true
	}
	d := fillEnv(t, s)
	res, err := d.FillWindows(fillReq())
	if err != nil {
		t.Fatal(err)
	}
	if res.DeliveredPieces != 4 {
		t.Fatalf("delivered %d, want 4", res.DeliveredPieces)
	}
}

func TestFillWritesNothingUnverified(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	delete(s.arrive, 5) // second head chunk (pieces 4-7) never completes
	d := fillEnv(t, s)
	fillChunkTimeout = 60 * time.Millisecond
	res, err := d.FillWindows(fillReq())
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	head := onDisk(t, d)
	if int64(len(head)) != 4*mb || res.HeadBytes != 4*mb || !bytes.Equal(head, s.data[:4*mb]) {
		t.Fatalf("head = %d bytes (result %d): only the verified chunk may be on disk", len(head), res.HeadBytes)
	}
	if bytes.Contains(head, []byte{0xEE, 0xEE, 0xEE, 0xEE}) {
		t.Fatal("unverified bytes reached the disk")
	}
	if res.TailBytes != 0 || exists(d.tailPath(fillKey.Hash, fillKey.FileIdx)) {
		t.Fatal("the tail must not start after the head failed")
	}
}

func TestFillTimesOutPerFile(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	delete(s.arrive, 0)
	d := fillEnv(t, s)
	fillFileTimeout = 40 * time.Millisecond // below the chunk limit: the file limit fires
	if _, err := d.FillWindows(fillReq()); !errors.Is(err, ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if exists(d.filePath(fillKey.Hash, fillKey.FileIdx)) {
		t.Fatal("a head was created without a verified byte")
	}
}

func TestFillResumesFromAPartialHead(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	// A scan wrote the first 4 MiB earlier.
	d.writeHeadLocked(d.filePath(fillKey.Hash, fillKey.FileIdx), 0, s.data[:4*mb])
	res, err := d.FillWindows(fillReq())
	if err != nil {
		t.Fatal(err)
	}
	if res.HeadBytes != 5*mb {
		t.Fatalf("HeadBytes = %d, want the 5 MiB that were missing", res.HeadBytes)
	}
	for _, r := range s.requests {
		if r[0] < 4*mb { // below the resume point (the tail starts at 27 MiB)
			t.Fatalf("request at %d re-fetched the head that was already there", r[0])
		}
	}
	if !bytes.Equal(onDisk(t, d), s.data[:9*mb]) {
		t.Fatal("resumed head differs from the torrent")
	}
}

func TestFillOfAShortFile(t *testing.T) {
	const small = 3 * mb // smaller than both windows
	s := newSwarm(small).allArrive()
	d := fillEnv(t, s)
	res, err := d.FillWindows(FillRequest{Key: fillKey, FileSize: small, Policy: EvictNone})
	if err != nil {
		t.Fatal(err)
	}
	if res.HeadBytes != small || res.TailBytes != small {
		t.Fatalf("result = %+v", res)
	}
	if !d.TailReady(fillKey.Hash, fillKey.FileIdx) || !bytes.Equal(onDisk(t, d), s.data) {
		t.Fatal("short file not warm")
	}
	for _, r := range s.requests {
		if r[0]+r[1] > small {
			t.Fatalf("request %v beyond the file", r)
		}
	}
	if again, err := d.FillWindows(FillRequest{Key: fillKey, FileSize: small, Policy: EvictNone}); err != nil || !again.AlreadyWarm {
		t.Fatalf("second call: %+v %v", again, err)
	}
}

// crowded lays out three media files of 400 MiB (head 300, tail 100) so the quota is
// 176 MiB over; a fill reserving 14 MiB then needs exactly one victim.
func crowded(t *testing.T, d *DiskWarmupCache, ages map[string]time.Duration) {
	t.Helper()
	for stem, age := range ages {
		sparseFile(t, d.dir+"/"+stem+warmupSuffix, 300*mb, age)
		sparseFile(t, d.dir+"/"+stem+tailSuffix, 100*mb, age)
	}
	setTotal(d, 1200*mb)
}

func TestFillReservesRoomBeforeAnyFetch(t *testing.T) {
	for _, policy := range []EvictPolicy{EvictNone, EvictNeverPlayed} {
		s := newSwarm(fillFile).allArrive()
		d := fillEnv(t, s)
		crowded(t, d, map[string]time.Duration{"a-1": 3 * time.Hour, "b-1": 2 * time.Hour, "c-1": time.Hour})
		IsPlayed = func(FileKey) bool { return true } // nothing may be evicted
		var evicted int
		OnEvicted = func(ev []Eviction) { evicted += len(ev) }
		req := fillReq()
		req.Policy = policy
		res, err := d.FillWindows(req)
		if !errors.Is(err, ErrNoRoom) {
			t.Fatalf("policy %d: err = %v, want ErrNoRoom", policy, err)
		}
		if s.fetchCount() != 0 || s.requestCount() != 0 {
			t.Fatalf("policy %d: %d fetches, %d requests before ErrNoRoom", policy, s.fetchCount(), s.requestCount())
		}
		if res.HeadBytes != 0 || res.TailBytes != 0 || evicted != 0 {
			t.Fatalf("policy %d: result %+v, evicted %d", policy, res, evicted)
		}
		for _, stem := range []string{"a-1", "b-1", "c-1"} {
			if !exists(d.dir + "/" + stem + warmupSuffix) {
				t.Fatalf("policy %d: %s lost", policy, stem)
			}
		}
	}
}

func TestFillEvictsOnlyNeverPlayedOldestFirst(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	// c is the oldest of all but played; a is the oldest never-played.
	crowded(t, d, map[string]time.Duration{"a-1": 2 * time.Hour, "b-1": time.Hour, "c-1": 3 * time.Hour})
	IsPlayed = func(k FileKey) bool { return k.Hash == "c" }
	var got []Eviction
	OnEvicted = func(ev []Eviction) { got = append(got, ev...) }
	req := fillReq()
	req.Trigger = TriggerWarmAdd
	res, err := d.FillWindows(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Evicted != 1 || len(got) != 1 || got[0].Key.Hash != "a" || got[0].Trigger != TriggerWarmAdd || got[0].Played {
		t.Fatalf("evicted %d: %+v", res.Evicted, got)
	}
	if exists(d.dir+"/a-1"+warmupSuffix) || exists(d.dir+"/a-1"+tailSuffix) {
		t.Fatal("a survived")
	}
	for _, stem := range []string{"b-1", "c-1"} {
		if !exists(d.dir+"/"+stem+warmupSuffix) || !exists(d.dir+"/"+stem+tailSuffix) {
			t.Fatalf("%s was evicted", stem)
		}
	}
}

func TestFillRespectsTheProtectSet(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	crowded(t, d, map[string]time.Duration{"a-1": 2 * time.Hour, "b-1": time.Hour, "c-1": 3 * time.Hour})
	IsPlayed = func(k FileKey) bool { return k.Hash == "c" }
	req := fillReq()
	req.Protect = func(k FileKey) bool { return k.Hash == "a" }
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
	if !exists(d.dir+"/a-1"+warmupSuffix) || exists(d.dir+"/b-1"+warmupSuffix) {
		t.Fatal("the protected file must stay and the next never-played one must go")
	}
}

func TestFillEvictionIsAllOrNothing(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	crowded(t, d, map[string]time.Duration{"a-1": 2 * time.Hour, "b-1": time.Hour, "c-1": 3 * time.Hour})
	IsPlayed = func(k FileKey) bool { return k.Hash == "c" }
	req := fillReq()
	req.Protect = func(k FileKey) bool { return k.Hash != "c" } // only the played file is left
	if _, err := d.FillWindows(req); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("err = %v, want ErrNoRoom", err)
	}
	for _, stem := range []string{"a-1", "b-1", "c-1"} {
		if !exists(d.dir+"/"+stem+warmupSuffix) || !exists(d.dir+"/"+stem+tailSuffix) {
			t.Fatalf("%s was evicted although the room could not be made", stem)
		}
	}
	if s.fetchCount() != 0 {
		t.Fatal("fetched without room")
	}
}

func TestFillStopsBetweenChunks(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	req := fillReq()
	// Stop is polled before every chunk and while one waits; it turns true once the
	// first chunk is on disk.
	req.Stop = func() bool { return exists(d.filePath(fillKey.Hash, fillKey.FileIdx)) }
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped", err)
	}
	if res.HeadBytes != 4*mb || int64(len(onDisk(t, d))) != 4*mb {
		t.Fatalf("result %+v: the first chunk should be written and no more", res)
	}
}

func TestFillEvictedUnderUsNeverRecreatesTheHead(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	s.onRequest = func(call int) {
		if call == 3 { // third head chunk: 8 MiB were written, now the files go
			d.removeHashFiles(fillKey.Hash)
		}
	}
	res, err := d.FillWindows(fillReq())
	if !errors.Is(err, ErrEvicted) {
		t.Fatalf("err = %v, want ErrEvicted", err)
	}
	if res.HeadBytes != 8*mb {
		t.Fatalf("HeadBytes = %d, want what this fill wrote", res.HeadBytes)
	}
	if exists(d.filePath(fillKey.Hash, fillKey.FileIdx)) || exists(d.tailPath(fillKey.Hash, fillKey.FileIdx)) {
		t.Fatal("the fill re-created a file that was evicted under it")
	}
}

func TestFillEvictedUnderUsNeverRecreatesTheTail(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	s.onRequest = func(call int) {
		if call == 5 { // second tail chunk: 4 MiB of tail were written
			d.removeHashFiles(fillKey.Hash)
		}
	}
	if _, err := d.FillWindows(fillReq()); !errors.Is(err, ErrEvicted) {
		t.Fatalf("err = %v, want ErrEvicted", err)
	}
	if exists(d.tailPath(fillKey.Hash, fillKey.FileIdx)) {
		t.Fatal("the fill re-created a tail that was evicted under it")
	}
}

func TestFillNeedsVerificationAndFetchWired(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	RangeVerified = nil
	if _, err := d.FillWindows(fillReq()); !errors.Is(err, ErrNotWired) {
		t.Fatalf("err = %v, want ErrNotWired: never write what cannot be verified", err)
	}
	if s.fetchCount() != 0 || exists(d.filePath(fillKey.Hash, fillKey.FileIdx)) {
		t.Fatal("something was fetched or written")
	}
}

func TestFillAsksAgainWhenTheReaderClosedWithoutVerifying(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	s.slow, s.dropAsked = true, true // each piece needs a request that survives two reads
	d := fillEnv(t, s)
	res, err := d.FillWindows(fillReq())
	if err != nil {
		t.Fatalf("err = %v: the request was not repeated after the first read", err)
	}
	if res.HeadBytes != 9*mb || res.TailBytes != 5*mb || !bytes.Equal(onDisk(t, d), s.data[:9*mb]) {
		t.Fatalf("result = %+v", res)
	}
}

func TestFillEvictedDuringTheFirstTailChunk(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	s.onRequest = func(call int) {
		if call == 4 { // first tail chunk: the tail has no floor yet
			d.removeHashFiles(fillKey.Hash)
		}
	}
	res, err := d.FillWindows(fillReq())
	if !errors.Is(err, ErrEvicted) {
		t.Fatalf("err = %v, want ErrEvicted (result %+v)", err, res)
	}
	if exists(d.tailPath(fillKey.Hash, fillKey.FileIdx)) || exists(d.filePath(fillKey.Hash, fillKey.FileIdx)) {
		t.Fatal("the fill re-created a file that was evicted under it")
	}
}

func TestFillRefusesEvictAnyAndAnEmptyHash(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	req := fillReq()
	req.Policy = EvictAny
	if _, err := d.FillWindows(req); err == nil {
		t.Fatal("EvictAny accepted: it would evict played files")
	}
	req = fillReq()
	req.Key.Hash = ""
	if _, err := d.FillWindows(req); err == nil {
		t.Fatal("empty hash accepted")
	}
	if s.fetchCount() != 0 {
		t.Fatal("fetched for a refused request")
	}
}

func TestFillStopsWhileWaitingForPieces(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	delete(s.arrive, 0) // the first chunk never verifies
	d := fillEnv(t, s)
	req := fillReq()
	req.Stop = func() bool { return s.fetchCount() >= 3 }
	if _, err := d.FillWindows(req); !errors.Is(err, ErrStopped) {
		t.Fatalf("err = %v, want ErrStopped long before the chunk limit", err)
	}
}

func TestFillTimeoutKeepsTheLastFetchError(t *testing.T) {
	s := newSwarm(fillFile) // nothing arrives
	d := fillEnv(t, s)
	fillChunkTimeout = 30 * time.Millisecond
	TailFetch = func(string, int, int64, []byte) (int, error) { return 0, errors.New("torrent dropped") }
	_, err := d.FillWindows(fillReq())
	if !errors.Is(err, ErrTimeout) || !strings.Contains(err.Error(), "torrent dropped") {
		t.Fatalf("err = %v, want ErrTimeout carrying the fetch error", err)
	}
}

// A removal on another goroutine while the fill runs: -race checks the lock order, and
// whatever the interleaving the fill ends with success or one of its own errors.
func TestFillBesideRemovals(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				d.removeHashFiles(fillKey.Hash)
				time.Sleep(time.Millisecond)
			}
		}
	}()
	_, err := d.FillWindows(fillReq())
	close(stop)
	<-done
	if err != nil && !errors.Is(err, ErrEvicted) {
		t.Fatalf("err = %v", err)
	}
}

// RoomOnly is the pre-flight of catch-up (Readiness step 3): it answers "already warm"
// and "is there room" and does nothing else.
func TestFillRoomOnlyNeverFetchesOrRequests(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	req := fillReq()
	req.Policy, req.RoomOnly = EvictNone, true
	res, err := d.FillWindows(req)
	if err != nil || res.AlreadyWarm || res.HeadBytes != 0 || res.TailBytes != 0 || res.DeliveredPieces != 0 {
		t.Fatalf("room available: res=%+v err=%v, want a zero result and nil", res, err)
	}
	if s.fetchCount() != 0 || s.requestCount() != 0 {
		t.Fatalf("%d fetches, %d requests: RoomOnly must not touch the swarm", s.fetchCount(), s.requestCount())
	}
	if len(onDisk(t, d)) != 0 {
		t.Fatal("RoomOnly wrote a head")
	}
}

func TestFillRoomOnlyReportsAWarmFileAndFetchesNothing(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	if _, err := d.FillWindows(fillReq()); err != nil {
		t.Fatal(err)
	}
	fetches, reqs := s.fetchCount(), s.requestCount()
	req := fillReq()
	req.Policy, req.RoomOnly = EvictNone, true
	res, err := d.FillWindows(req)
	if err != nil || !res.AlreadyWarm {
		t.Fatalf("res=%+v err=%v, want AlreadyWarm", res, err)
	}
	if s.fetchCount() != fetches || s.requestCount() != reqs {
		t.Fatal("RoomOnly fetched for a warm file")
	}
}

func TestFillRoomOnlyWithEvictNoneReportsNoRoomAndEvictsNothing(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	// Nothing is played, so an evicting policy could make room; EvictNone must not.
	crowded(t, d, map[string]time.Duration{"a-1": 3 * time.Hour, "b-1": 2 * time.Hour, "c-1": time.Hour})
	var evicted int
	OnEvicted = func(ev []Eviction) { evicted += len(ev) }
	req := fillReq()
	req.Policy, req.RoomOnly = EvictNone, true
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrNoRoom) {
		t.Fatalf("err = %v, want ErrNoRoom", err)
	}
	if res.Evicted != 0 || evicted != 0 || s.fetchCount() != 0 || s.requestCount() != 0 {
		t.Fatalf("res=%+v evicted=%d fetches=%d requests=%d", res, evicted, s.fetchCount(), s.requestCount())
	}
	for _, stem := range []string{"a-1", "b-1", "c-1"} {
		if !exists(d.dir+"/"+stem+warmupSuffix) || !exists(d.dir+"/"+stem+tailSuffix) {
			t.Fatalf("%s was evicted", stem)
		}
	}
}

func TestRollingCatchupRoomOnlyUsesTheRealVictimRules(t *testing.T) {
	for _, eligible := range []bool{false, true} {
		name := "blocked"
		if eligible {
			name = "room"
		}
		t.Run(name, func(t *testing.T) {
			s := newSwarm(fillFile).allArrive()
			d := fillEnv(t, s)
			played, open, protected, victim := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
			stems := []string{"malformed-1", played + "-1", open + "-1", protected + "-1", victim + "-1"}
			for i, stem := range stems {
				sparseFile(t, d.dir+"/"+stem+warmupSuffix, 205*mb, time.Duration(len(stems)-i)*time.Hour)
			}
			candidate := FileKey{Hash: strings.Repeat("e", 40), FileIdx: 1}
			sparseFile(t, d.filePath(candidate.Hash, candidate.FileIdx), mb, 10*time.Hour)
			setTotal(d, 1026*mb)
			IsPlayed = func(k FileKey) bool { return k.Hash == played }
			oldOpen := IsOpen
			t.Cleanup(func() { IsOpen = oldOpen })
			IsOpen = func(k FileKey) bool { return k.Hash == open }
			req := fillReq()
			req.Key, req.Trigger, req.RoomOnly = candidate, TriggerCatchup, true
			req.Protect = func(k FileKey) bool { return k.Hash == protected || (!eligible && k.Hash == victim) }
			var evicted []Eviction
			OnEvicted = func(ev []Eviction) {
				if s.fetchCount() == 0 {
					t.Error("eviction before the first verified fetch")
				}
				evicted = append(evicted, ev...)
			}
			walks := d.walks.Load()
			res, err := d.FillWindows(req)
			if (eligible && err != nil) || (!eligible && !errors.Is(err, ErrNoRoom)) {
				t.Fatalf("preflight: res=%+v err=%v", res, err)
			}
			if res != (FillResult{}) || len(evicted) != 0 || s.fetchCount() != 0 || s.requestCount() != 0 || d.TrackedBytes() != 1026*mb || d.walks.Load() != walks {
				t.Fatalf("preflight changed state: res=%+v evictions=%v tracked=%d", res, evicted, d.TrackedBytes())
			}
			for _, stem := range stems {
				if !exists(d.dir + "/" + stem + warmupSuffix) {
					t.Fatalf("preflight removed %s", stem)
				}
			}

			req.RoomOnly = false
			res, err = d.FillWindows(req)
			if eligible {
				if err != nil || len(evicted) != 1 || evicted[0].Key.Hash != victim || d.TrackedBytes() > quota || res.HeadBytes != 8*mb || res.TailBytes != 5*mb {
					t.Fatalf("fill: res=%+v err=%v evictions=%v tracked=%d", res, err, evicted, d.TrackedBytes())
				}
			} else if !errors.Is(err, ErrNoRoom) || len(evicted) != 0 || s.fetchCount() != 0 {
				t.Fatalf("blocked fill: res=%+v err=%v evictions=%v", res, err, evicted)
			}
			for i, stem := range stems {
				want := !eligible || i < len(stems)-1
				if exists(d.dir+"/"+stem+warmupSuffix) != want {
					t.Fatalf("fill: %s presence, want %v", stem, want)
				}
			}
		})
	}
}

func TestRollingCatchupOnlyMakesTheRoomItNeeds(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	oldest, next, held := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	sparseFile(t, d.filePath(oldest, 1), 16*mb, 3*time.Hour)
	sparseFile(t, d.filePath(next, 1), 16*mb, 2*time.Hour)
	sparseFile(t, d.filePath(held, 1), quota-32*mb, time.Hour)
	setTotal(d, quota)

	req := fillReq()
	req.Trigger = TriggerCatchup
	req.Protect = func(k FileKey) bool { return k.Hash == held }
	originalFetch := TailFetch
	stop := false
	req.Stop = func() bool { return stop }
	TailFetch = func(hash string, id int, off int64, dst []byte) (int, error) {
		stop = true // stop after bytes arrive, before any eviction
		return originalFetch(hash, id, off, dst)
	}
	if res, err := d.FillWindows(req); !errors.Is(err, ErrStopped) || res.Evicted != 0 || !exists(d.filePath(oldest, 1)) {
		t.Fatalf("stopped fill: res=%+v err=%v", res, err)
	}

	TailFetch = originalFetch
	stop = false
	if res, err := d.FillWindows(req); err != nil || res.Evicted != 1 || !exists(d.filePath(next, 1)) || d.TrackedBytes() != quota-2*mb {
		t.Fatalf("fill: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestRollingCatchupRechecksProtectionBeforeRemovingVictim(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	oldest, next, held := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	sparseFile(t, d.filePath(oldest, 1), 16*mb, 3*time.Hour)
	sparseFile(t, d.filePath(next, 1), 16*mb, 2*time.Hour)
	sparseFile(t, d.filePath(held, 1), quota-32*mb, time.Hour)
	setTotal(d, quota)

	req := fillReq()
	req.Trigger = TriggerCatchup
	checks := 0
	req.Protect = func(k FileKey) bool {
		if k.Hash == oldest {
			checks++
			return checks >= 3 // eligible in both walks, newly protected at unlink
		}
		return k.Hash == held
	}
	if res, err := d.FillWindows(req); err != nil || res.Evicted != 1 || !exists(d.filePath(oldest, 1)) || exists(d.filePath(next, 1)) {
		t.Fatalf("fill with newly protected file: res=%+v err=%v checks=%d", res, err, checks)
	}
}

func TestRollingCatchupExactSwapWithPartialBlocks(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	victim, held := strings.Repeat("a", 40), strings.Repeat("b", 40)
	head, tail := 9*mb, 5*mb
	sparseFile(t, d.filePath(victim, 1), head+tail-2*tailPage, 2*time.Hour)
	sparseFile(t, d.filePath(held, 1), quota-head-tail, time.Hour)

	// A partial page in each window is already allocated. Preserve that existing
	// contribution when computing room for the rest of the two windows.
	d.writeHeadLocked(d.filePath(fillKey.Hash, fillKey.FileIdx), 0, s.data[:1])
	d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[fillFile-tail:fillFile-tail+1], fillFile-tail, fillFile)
	setTotal(d, quota)
	oldAllocated := allocatedBytes
	t.Cleanup(func() { allocatedBytes = oldAllocated })
	allocatedBytes = func(fi os.FileInfo) int64 { return fillBlockEnd(fi.Size()) }

	req := fillReq()
	req.Trigger = TriggerCatchup
	req.Protect = func(k FileKey) bool { return k.Hash == held }
	if res, err := d.FillWindows(req); err != nil || res.Evicted != 1 || d.TrackedBytes() != quota || !d.TailReady(fillKey.Hash, fillKey.FileIdx) {
		t.Fatalf("exact swap: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestRollingCatchupWritesAlreadyAllocatedBlocksAtQuota(t *testing.T) {
	s := newSwarm(tailPage).allArrive()
	d := fillEnv(t, s)
	FileSize, TailWarmupSize = tailPage, tailPage
	allocatedBytes = diskBytes
	d.writeHeadLocked(d.filePath(fillKey.Hash, fillKey.FileIdx), 0, s.data[:1])
	d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[:1], 0, tailPage)
	if got := d.TrackedBytes(); got != 2*tailPage {
		t.Skipf("test requires two allocated 4 KiB blocks, filesystem reported %d bytes", got)
	}
	setTotal(d, quota) // remaining capacity is held by other cache entries
	req := fillReq()
	req.FileSize, req.Trigger = tailPage, TriggerCatchup
	if res, err := d.FillWindows(req); err != nil || res.HeadBytes != tailPage-1 || res.TailBytes != tailPage-1 || d.TrackedBytes() != quota {
		t.Fatalf("fill in place: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestRollingCatchupStopsWhenAnotherWriterTakesTheRoom(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	victim, held := strings.Repeat("a", 40), strings.Repeat("b", 40)
	sparseFile(t, d.filePath(victim, 1), 16*mb, 2*time.Hour)
	sparseFile(t, d.filePath(held, 1), quota-16*mb, time.Hour)
	setTotal(d, quota)

	req := fillReq()
	req.Trigger = TriggerCatchup
	req.Protect = func(k FileKey) bool { return k.Hash == held }
	originalFetch := TailFetch
	wrote := false
	TailFetch = func(hash string, id int, off int64, dst []byte) (int, error) {
		if off >= TailStart(fillFile) && !wrote {
			wrote = true
			d.writeHeadLocked(d.filePath("concurrent", 1), 0, s.data[:4*mb])
		}
		return originalFetch(hash, id, off, dst)
	}
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrNoRoom) || res.Evicted != 0 || res.HeadBytes != 0 || res.TailBytes != 0 ||
		d.TrackedBytes() != quota+4*mb || !exists(d.filePath(held, 1)) || !exists(d.filePath(victim, 1)) ||
		!exists(d.filePath("concurrent", 1)) {
		t.Fatalf("fill with competing write: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestCatchupWithoutEvidenceStopsWhenAnotherWriterTakesTheRoom(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	setTotal(d, quota-14*mb)
	req := fillReq()
	req.Trigger, req.Policy = TriggerCatchup, EvictNone
	fetch := TailFetch
	wrote := false
	TailFetch = func(hash string, id int, off int64, dst []byte) (int, error) {
		if !wrote {
			wrote = true
			d.writeHeadLocked(d.filePath("competing", 1), 0, s.data[:4*mb])
		}
		return fetch(hash, id, off, dst)
	}

	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrNoRoom) || res.Evicted != 0 || res.HeadBytes != 9*mb || res.TailBytes != 0 ||
		d.TrackedBytes() != quota-mb || !exists(d.filePath("competing", 1)) || exists(d.tailPath(fillKey.Hash, fillKey.FileIdx)) {
		t.Fatalf("fill with competing write: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestCatchupSettlesDelayedAllocationBeforeWriting(t *testing.T) {
	for _, policy := range []EvictPolicy{EvictNone, EvictNeverPlayed} {
		t.Run(fmt.Sprint(policy), func(t *testing.T) {
			s := newSwarm(tailPage).allArrive()
			d := fillEnv(t, s)
			persistTails = false // both ordinary writes are still awaiting writeback
			FileSize, TailWarmupSize = tailPage, tailPage
			head, tail := d.filePath(fillKey.Hash, fillKey.FileIdx), d.tailPath(fillKey.Hash, fillKey.FileIdx)
			d.writeHeadLocked(head, 0, s.data[:1])
			d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[:1], 0, tailPage)

			// The initial ledger saw only the one-byte fallback. Model both pages
			// becoming reportable later, while another writer already holds the rest.
			allocatedBytes = func(fi os.FileInfo) int64 { return fillBlockEnd(fi.Size()) }
			setTotal(d, quota)
			req := fillReq()
			req.FileSize, req.Trigger, req.Policy = tailPage, TriggerCatchup, policy
			res, err := d.FillWindows(req)
			if !errors.Is(err, ErrNoRoom) || res.HeadBytes != 0 || res.TailBytes != 0 || d.headSize(head) != 1 {
				t.Fatalf("stale accounting allowed a write: res=%+v err=%v", res, err)
			}
			if covered, _ := d.tailCovered(tail); covered != 1 {
				t.Fatalf("tail coverage after rejection: %d bytes", covered)
			}
			if d.TrackedBytes() != quota+2*(tailPage-1) {
				t.Fatalf("stale allocation was not reconciled: tracked=%d", d.TrackedBytes())
			}
		})
	}
}

func TestRollingCatchupMeasuresStagedTailAllocation(t *testing.T) {
	s := newSwarm(9 * tailPage).allArrive()
	d := fillEnv(t, s)
	FileSize, TailWarmupSize = tailPage, 9*tailPage
	hpath, path := d.filePath(fillKey.Hash, fillKey.FileIdx), d.tailPath(fillKey.Hash, fillKey.FileIdx)
	baseHash := strings.Repeat("a", 40)
	base := d.filePath(baseHash, 1)
	sparseFile(t, base, quota-10*tailPage, time.Hour)
	for _, page := range []int64{2, 4, 6, 8} {
		d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[page*tailPage:(page+1)*tailPage], page*tailPage, 9*tailPage)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_SYNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	d.replaceHandle(path, &cachedHandle{f: f})

	// Model an extent metadata block charged when the first two-page gap is
	// closed. Apply it to both the staging inode and an in-place tail write.
	allocatedBytes = func(fi os.FileInfo) int64 {
		switch {
		case fi.Name() == filepath.Base(base):
			return fi.Size()
		case fi.Size() == 9*tailPage:
			n := int64(4 * tailPage)
			data := make([]byte, 1)
			if fi.Name() == filepath.Base(path) {
				if _, err := f.ReadAt(data, 0); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(fi.Name(), fillStagePrefix) || data[0] != 0 {
				n += 3 * tailPage
			}
			return n
		default:
			return fillBlockEnd(fi.Size())
		}
	}
	// The late writer leaves two pages free. The first tail write needs three
	// including metadata, and the protected baseline cannot be evicted to fit it.
	d.credit(path, 4*tailPage)
	setTotal(d, quota-6*tailPage)
	req := fillReq()
	req.FileSize, req.Trigger = 9*tailPage, TriggerCatchup
	// Compete after admission, when the head has been committed.
	wrote := false
	req.Stop = func() bool {
		if !wrote && d.headSize(hpath) == tailPage {
			wrote = true
			d.writeTail("competing", 1, s.data[:3*tailPage], 0, 3*tailPage)
		}
		return false
	}
	req.Protect = func(k FileKey) bool { return k.Hash == baseHash }
	before := WrittenBytes()
	res, err := d.FillWindows(req)
	if n := WrittenBytes() - before; n != uint64(4*tailPage) {
		t.Fatalf("written bytes = %d, want only the head and competing write", n)
	}
	if !errors.Is(err, ErrNoRoom) || res.Evicted != 0 || res.HeadBytes != tailPage || res.TailBytes != 0 ||
		d.TrackedBytes() != quota-2*tailPage {
		t.Fatalf("tail allocation exceeded available room: res=%+v err=%v tracked=%d ledger=%v", res, err, d.TrackedBytes(), d.ledger)
	}
	if covered, _ := d.tailCovered(path); covered != 4*tailPage {
		t.Fatalf("rejected write changed tail coverage: %d bytes", covered)
	}
	got := make([]byte, tailPage)
	if n, err := d.ReadTail(fillKey.Hash, fillKey.FileIdx, got, 2*tailPage, 9*tailPage); err != nil || n != len(got) ||
		!bytes.Equal(got, s.data[2*tailPage:3*tailPage]) {
		t.Fatalf("rejected write lost a verified extent: n=%d err=%v", n, err)
	}
}

func TestCatchupCreditsMeasuredAllocation(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	// Model allocation below logical length, as on a compressing filesystem.
	allocatedBytes = func(fi os.FileInfo) int64 {
		if strings.HasPrefix(fi.Name(), fillStagePrefix) {
			return fi.Size() / 2
		}
		return fi.Size()
	}
	setTotal(d, quota-14*mb)
	fetch := TailFetch
	wrote := false
	TailFetch = func(hash string, id int, off int64, dst []byte) (int, error) {
		if !wrote {
			wrote = true
			d.writeHeadLocked(d.filePath("competing", 1), 0, s.data[:7*mb])
		}
		return fetch(hash, id, off, dst)
	}
	req := fillReq()
	req.Trigger, req.Policy = TriggerCatchup, EvictNone
	res, err := d.FillWindows(req)
	if err != nil || res.HeadBytes != 9*mb || res.TailBytes != 5*mb || d.TrackedBytes() != quota {
		t.Fatalf("measured exact fit: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestRollingCatchupUsesMeasuredExcessOnTheNextPass(t *testing.T) {
	s := newSwarm(2 * tailPage).allArrive()
	d := fillEnv(t, s)
	FileSize, TailWarmupSize = tailPage, 2*tailPage
	older, newer, held := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	sparseFile(t, d.filePath(older, 1), 2*tailPage, 3*time.Hour)
	sparseFile(t, d.filePath(newer, 1), tailPage, 2*time.Hour)
	sparseFile(t, d.filePath(held, 1), quota-4*tailPage, time.Hour)
	setTotal(d, quota-tailPage)
	allocatedBytes = func(fi os.FileInfo) int64 {
		if fi.Size() == 2*tailPage && strings.HasPrefix(fi.Name(), fillStagePrefix) {
			return 3 * tailPage
		}
		return fi.Size()
	}
	req := fillReq()
	req.FileSize, req.Trigger = 2*tailPage, TriggerCatchup
	req.Protect = func(k FileKey) bool { return k.Hash == held }
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrNoRoom) || res.Evicted != 1 || res.TailBytes != 0 ||
		exists(d.filePath(older, 1)) || !exists(d.filePath(newer, 1)) {
		t.Fatalf("first pass: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}

	res, err = d.FillWindows(req)
	if err != nil || res.Evicted != 1 || res.HeadBytes != 0 || res.TailBytes != 2*tailPage ||
		exists(d.filePath(newer, 1)) || d.TrackedBytes() != quota {
		t.Fatalf("second pass: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestCatchupStartupRemovesStagesAndRechecksExistingAllocation(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	head := d.filePath("existing", 1)
	stage := filepath.Join(d.dir, fillStagePrefix+"interrupted")
	for _, path := range []string{head, stage} {
		if err := os.WriteFile(path, s.data[:headReadyFloor], 0644); err != nil {
			t.Fatal(err)
		}
	}
	total, _, _, err := d.scanAtStart(false)
	if err != nil || total != headReadyFloor || exists(stage) {
		t.Fatalf("startup scan: total=%d stage exists=%t err=%v", total, exists(stage), err)
	}

	// Model an existing window whose block count settled after the scan.
	allocatedBytes = func(fi os.FileInfo) int64 {
		if fi.Name() == filepath.Base(head) {
			return fi.Size() + tailPage
		}
		return fi.Size()
	}
	setTotal(d, quota-14*mb)
	req := fillReq()
	req.Trigger, req.Policy = TriggerCatchup, EvictNone
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrNoRoom) || res.HeadBytes != 9*mb || res.TailBytes != 4*mb ||
		d.TrackedBytes() != quota-mb+tailPage {
		t.Fatalf("catch-up after restart: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
}

func TestRollingCatchupLateDownloadFailureKeepsBothWindowsAndVictim(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	delete(s.arrive, 31) // only the final tail chunk cannot verify
	d := fillEnv(t, s)
	victim, held := strings.Repeat("a", 40), strings.Repeat("b", 40)
	sparseFile(t, d.filePath(victim, 1), 16*mb, 2*time.Hour)
	sparseFile(t, d.filePath(held, 1), quota-16*mb-mb-mb/2, time.Hour)
	d.writeHeadLocked(d.filePath(fillKey.Hash, fillKey.FileIdx), 0, s.data[:mb])
	start := TailStart(fillFile)
	d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[start:start+mb/2], start, fillFile)
	setTotal(d, quota)
	req := fillReq()
	req.Trigger = TriggerCatchup
	req.Protect = func(k FileKey) bool { return k.Hash == held }
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrTimeout) || !s.asked[31] {
		t.Fatalf("want timeout on final piece, got %+v %v", res, err)
	}
	tail := make([]byte, mb/2)
	n, readErr := d.ReadTail(fillKey.Hash, fillKey.FileIdx, tail, start, fillFile)
	if readErr != nil || n != len(tail) || !bytes.Equal(tail, s.data[start:start+mb/2]) {
		t.Fatalf("lost the original tail: n=%d err=%v", n, readErr)
	}
	if res.Evicted != 0 || !exists(d.filePath(victim, 1)) || res.HeadBytes != 0 || res.TailBytes != 0 ||
		!bytes.Equal(onDisk(t, d), s.data[:mb]) || d.TrackedBytes() != quota {
		t.Fatalf("failed download changed the cache: %+v tracked=%d", res, d.TrackedBytes())
	}
	if stages, err := filepath.Glob(filepath.Join(d.dir, fillStagePrefix+"*")); err != nil || len(stages) > 0 {
		t.Fatalf("scratch files after failure: %v %v", stages, err)
	}
}

func TestRollingCatchupReplaysOnlyRemainingGapsAtQuota(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	diskQuotaGB = 128
	// A simulated baseline leaves exactly enough room for both windows.
	setTotal(d, quotaBytes()-FileSize-TailWarmupSize)
	start := TailStart(fillFile)
	s.onRequest = func(call int) {
		if call == 2 {
			d.writeHeadLocked(d.filePath(fillKey.Hash, fillKey.FileIdx), 0, s.data[:mb])
			d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[start:start+mb], start, fillFile)
		}
	}
	req := fillReq()
	req.Trigger = TriggerCatchup
	res, err := d.FillWindows(req)
	if err != nil || res.HeadBytes != 8*mb || res.TailBytes != 4*mb || d.TrackedBytes() != 128<<30 {
		t.Fatalf("fill after scan: %+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}
	if !bytes.Equal(onDisk(t, d), s.data[:FileSize]) || !bytes.Equal(readTailWindow(t, d), s.data[start:]) {
		t.Fatal("resumed window bytes differ from the torrent")
	}
}

func TestRollingCatchupNeverRecreatesWindowsRemovedDuringFetch(t *testing.T) {
	s := newSwarm(fillFile).allArrive()
	d := fillEnv(t, s)
	d.writeHeadLocked(d.filePath(fillKey.Hash, fillKey.FileIdx), 0, s.data[:mb])
	s.onRequest = func(call int) {
		if call == 3 {
			d.removeHashFiles(fillKey.Hash)
		}
	}
	req := fillReq()
	req.Trigger = TriggerCatchup
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrEvicted) || res.HeadBytes != 0 || res.TailBytes != 0 ||
		exists(d.filePath(fillKey.Hash, 1)) || exists(d.tailPath(fillKey.Hash, 1)) {
		t.Fatalf("removed during fetch: %+v err=%v", res, err)
	}
}

func TestRollingCatchupDownloadsOverlappingWindowsOnce(t *testing.T) {
	s := newSwarm(tailPage).allArrive()
	d := fillEnv(t, s)
	req := fillReq()
	req.FileSize, req.Trigger = tailPage, TriggerCatchup
	res, err := d.FillWindows(req)
	// One fetch drives the download. The verified copy comes from RAM.
	if err != nil || s.fetchCount() != 1 || res.HeadBytes != tailPage || res.TailBytes != tailPage {
		t.Fatalf("short file: res=%+v err=%v fetches=%d", res, err, s.fetchCount())
	}
	tail := make([]byte, tailPage)
	n, err := d.ReadTail(fillKey.Hash, fillKey.FileIdx, tail, 0, tailPage)
	if err != nil || n != len(tail) || !bytes.Equal(tail, s.data) || !bytes.Equal(onDisk(t, d), s.data) {
		t.Fatalf("overlapping windows differ from the torrent: n=%d err=%v", n, err)
	}
}

func TestCatchupRequiresTheConfiguredIndexDirectory(t *testing.T) {
	s := newSwarm(tailPage).allArrive()
	d := fillEnv(t, s)
	req := fillReq()
	req.FileSize, req.Trigger = tailPage, TriggerCatchup
	for _, dir := range []string{"", t.TempDir()} {
		d.indexDir = dir
		if _, err := d.FillWindows(req); !errors.Is(err, ErrCacheDir) || s.fetchCount() != 0 {
			t.Fatalf("unconfigured or mismatched index: err=%v fetches=%d", err, s.fetchCount())
		}
	}
}

func TestRollingCatchupSettlesPendingWritesBeforeEviction(t *testing.T) {
	for _, outcome := range []string{"error", "cancel", "tail filled"} {
		t.Run(outcome, func(t *testing.T) {
			s := newSwarm(2 * tailPage).allArrive()
			d := fillEnv(t, s)
			FileSize, TailWarmupSize = tailPage, tailPage
			victim, held := strings.Repeat("a", 40), strings.Repeat("b", 40)
			vpath, pending := d.filePath(victim, 1), d.filePath(held, 1)
			sparseFile(t, vpath, tailPage, time.Hour)
			base := quota - 2*tailPage
			if outcome == "tail filled" {
				base -= tailPage
			}
			sparseFile(t, pending, base, time.Hour)
			d.credit(pending, base)
			d.credit(vpath, tailPage)
			d.writeHeadLocked(d.filePath(fillKey.Hash, fillKey.FileIdx), 0, s.data[:tailPage])
			req := fillReq()
			req.FileSize, req.Trigger = 2*tailPage, TriggerCatchup
			req.Protect = func(k FileKey) bool { return k.Hash == held }
			downloading := false
			s.onRequest = func(_ int) {
				downloading = true
				if outcome == "error" {
					// Opening a child of a regular file fails with ENOTDIR.
					d.markAllocationPending(filepath.Join(pending, "bad"))
				} else {
					d.markAllocationPending(pending)
				}
			}
			refreshed := false
			allocatedBytes = func(fi os.FileInfo) int64 {
				if downloading && fi.Name() == filepath.Base(pending) {
					refreshed = true
				}
				return fi.Size()
			}
			wrote := false
			req.Stop = func() bool {
				if !refreshed {
					return false
				}
				if outcome == "cancel" {
					return true
				}
				if outcome == "tail filled" && !wrote {
					wrote = true
					d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[tailPage:], tailPage, req.FileSize)
				}
				return false
			}
			res, err := d.FillWindows(req)
			if res.Evicted != 0 || !exists(vpath) {
				t.Fatalf("evicted before settling pending writes: %+v %v", res, err)
			}
			switch outcome {
			case "error":
				if err == nil || errors.Is(err, ErrNoRoom) {
					t.Fatalf("want refresh error, got %v", err)
				}
			case "cancel":
				if !errors.Is(err, ErrStopped) {
					t.Fatalf("want stopped after refresh, got %v", err)
				}
			case "tail filled":
				if err != nil || !wrote || res.TailBytes != 0 || !d.TailReady(fillKey.Hash, fillKey.FileIdx) {
					t.Fatalf("concurrent tail fill: %+v %v wrote=%t", res, err, wrote)
				}
			}
		})
	}
}

func TestTrafficCountsLogicalWindowWrites(t *testing.T) {
	s := newSwarm(4 * tailPage).allArrive()
	d := fillEnv(t, s)
	FileSize, TailWarmupSize = tailPage, tailPage
	before := WrittenBytes()
	key := fillKey
	d.writeHeadLocked(d.filePath(key.Hash, key.FileIdx), 1, s.data[:10]) // leaves a hole
	d.writeHeadLocked(d.filePath(key.Hash, key.FileIdx), 0, s.data[:10])
	d.writeTail(key.Hash, key.FileIdx, append(s.data[4*tailPage-10:], make([]byte, 5)...), 4*tailPage-10, 4*tailPage)
	if n := WrittenBytes() - before; n != 20 {
		t.Fatalf("ordinary writes = %d, want 10 head and 10 clipped tail bytes", n)
	}
	req := fillReq()
	req.FileSize, req.Trigger = 4*tailPage, TriggerCatchup
	if _, err := d.FillWindows(req); err != nil {
		t.Fatal(err)
	}
	if n := WrittenBytes() - before; n != uint64(2*tailPage) {
		t.Fatalf("including explicit fill = %d, want two windows without staging copies", n)
	}
}
