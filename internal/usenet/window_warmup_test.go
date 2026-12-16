package usenet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type warmStoreFixture struct {
	mu        sync.Mutex
	entries   map[[32]byte]verifiedBoundary
	capacity  bool
	reject    int64
	loads     int
	firstSave func()
}

func newWarmStore(capacity bool) *warmStoreFixture {
	return &warmStoreFixture{entries: make(map[[32]byte]verifiedBoundary), capacity: capacity}
}

func (s *warmStoreFixture) CanSave(ctx context.Context, _ [32]byte, _, _ int64) bool {
	return ctx.Err() == nil && s.capacity
}

func (s *warmStoreFixture) Load(_ context.Context, key [32]byte) (int64, []byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loads++
	b, ok := s.entries[key]
	return b.offset, b.data, ok
}

func (s *warmStoreFixture) Save(ctx context.Context, key [32]byte, offset int64, data []byte) bool {
	if s.firstSave != nil {
		s.firstSave()
	}
	if ctx.Err() != nil || s.reject > 0 && int64(len(data)) >= s.reject {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.entries[key]; !ok || len(data) >= len(old.data) {
		s.entries[key] = verifiedBoundary{offset, data}
	}
	return true
}

type warmSourceFixture struct {
	*stubSource
	mu     sync.Mutex
	warmed []string
	hints  []string
	block  func(context.Context, string) error
}

func (s *warmSourceFixture) fetchWindow(ctx context.Context, id string, limit int) (Article, bool, error) {
	if ctx.Err() != nil {
		return Article{}, false, context.Cause(ctx)
	}
	s.mu.Lock()
	s.warmed = append(s.warmed, id)
	s.mu.Unlock()
	if s.block != nil {
		if err := s.block(ctx, id); err != nil {
			return Article{}, true, err
		}
	}
	s.stubSource.mu.Lock()
	defer s.stubSource.mu.Unlock()
	a, ok := s.articles[id]
	if !ok || len(a.Data) > limit {
		return Article{}, true, ErrUnsupported
	}
	return a, true, nil
}

func (s *warmSourceFixture) Prefetch(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hints = append(s.hints, id)
}

func (s *warmSourceFixture) attempts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.warmed)
}

func warmDirectFixture(size, stride int) (*warmSourceFixture, []byte, []byte) {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i % 253)
	}
	copy(data, "\x1a\x45\xdf\xa3")
	count := (size + stride - 1) / stride
	source := &warmSourceFixture{stubSource: &stubSource{articles: make(map[string]Article)}}
	var nzb strings.Builder
	_, _ = nzb.WriteString(`<nzb><file subject="fixture.mkv"><segments>`)
	for i := range count {
		start := i * stride
		id := fmt.Sprintf("part%d@test", i+1)
		_, _ = fmt.Fprintf(&nzb, `<segment bytes="%d" number="%d">%s</segment>`, 2*stride, i+1, id)
		source.articles[id] = Article{Data: data[start:min(start+stride, size)], Size: int64(size), Begin: int64(start), Part: i + 1, Total: count}
	}
	_, _ = nzb.WriteString("</segments></file></nzb>")
	return source, []byte(nzb.String()), data
}

func awaitWarm(t *testing.T, lib *Library, done func(WindowWarmStats) bool) WindowWarmStats {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for stats := lib.WindowWarmStats(); ; stats = lib.WindowWarmStats() {
		if done(stats) {
			return stats
		}
		if time.Now().After(deadline) {
			t.Fatalf("warmup condition timed out: %+v", stats)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func awaitWarmEvent[T any](t *testing.T, events <-chan T) T {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(4 * time.Second):
		t.Fatal("warmup event timed out")
		var zero T
		return zero
	}
}

func startWarm(t *testing.T, lib *Library, busy func() bool) {
	t.Helper()
	if !lib.StartWindowWarmup(busy) || lib.StartWindowWarmup(busy) {
		t.Fatal("expected one warmup worker")
	}
	t.Cleanup(lib.StopWindowWarmup)
}

func TestWindowWarmupNewImportReusesEndpointsAndSuppressesHints(t *testing.T) {
	source, nzb, data := warmDirectFixture(20, 4)
	store := newWarmStore(true)
	dir := t.TempDir()
	lib := openWindowLibrary(t, dir, source, store, nil)
	startWarm(t, lib, nil)
	rel, err := lib.Add(t.Context(), nzb)
	if err != nil {
		t.Fatal(err)
	}
	stats := awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed == 1 })
	if stats.FetchStarts != 3 || stats.FetchedBytes != 12 || stats.EstimatedBytes != 12 ||
		!slices.Equal(source.attempts(), []string{"part2@test", "part3@test", "part4@test"}) {
		t.Fatalf("endpoints were fetched again: %+v %v", stats, source.attempts())
	}
	file := rel.Files[0]
	requireWindowRead(t, lib, file, 0, data)
	before := store.loads
	lib.PrefetchNext(file, 0)
	if store.loads != before || len(source.hints) != 0 {
		t.Fatal("covered hint performed disk I/O or requested NNTP")
	}
	if again, err := lib.Add(t.Context(), nzb); err != nil || again != rel || lib.WindowWarmStats().Enqueued != 1 {
		t.Fatalf("duplicate queued warmup: %v", err)
	}
	if _, err := lib.Add(t.Context(), []byte("<bad/>")); err == nil || lib.WindowWarmStats().Enqueued != 1 {
		t.Fatalf("invalid input queued warmup: %v", err)
	}
	lib.StopWindowWarmup()
	reopened := openWindowLibrary(t, dir, source, store, nil)
	startWarm(t, reopened, nil)
	if reopened.Get(rel.ID) == nil || reopened.WindowWarmStats().Enqueued != 0 {
		t.Fatal("restart queued warmup")
	}
	requireWindowRead(t, reopened, reopened.Get(rel.ID).Files[0], 4, data[4:8])
	reopened.PrefetchNext(reopened.Get(rel.ID).Files[0], 4)
	if len(source.hints) != 0 || len(source.attempts()) != 3 {
		t.Fatal("reopened cached playback fetched missing RAM history")
	}
	// A disk miss invalidates the remembered edge, allowing the ordinary hint.
	store.mu.Lock()
	delete(store.entries, file.windowKeys[windowHead])
	delete(store.entries, file.windowKeys[windowTail])
	store.mu.Unlock()
	requireWindowRead(t, reopened, reopened.Get(rel.ID).Files[0], 4, data[4:8])
	reopened.PrefetchNext(reopened.Get(rel.ID).Files[0], 4)
	if !slices.Equal(source.hints, []string{"part3@test"}) {
		t.Fatalf("cache miss left stale suppression: %v", source.hints)
	}
}

func TestWindowWarmupPausesAndResumesOnlyMissingArticle(t *testing.T) {
	for _, global := range []bool{false, true} {
		t.Run(fmt.Sprint(global), func(t *testing.T) {
			source, nzb, data := warmDirectFixture(20, 4)
			started, interrupted := make(chan struct{}), make(chan struct{})
			var once atomic.Bool
			source.block = func(ctx context.Context, id string) error {
				if id != "part3@test" || !once.CompareAndSwap(false, true) {
					return nil
				}
				close(started)
				<-ctx.Done()
				close(interrupted)
				return context.Cause(ctx)
			}
			var busy atomic.Bool
			var polls atomic.Uint64
			lib := openWindowLibrary(t, t.TempDir(), source, newWarmStore(true), nil)
			startWarm(t, lib, func() bool { polls.Add(1); return busy.Load() })
			rel, err := lib.Add(t.Context(), nzb)
			if err != nil {
				t.Fatal(err)
			}
			awaitWarmEvent(t, started)
			var release func()
			if global {
				busy.Store(true)
				release = func() { busy.Store(false) }
			} else {
				requireWindowRead(t, lib, rel.Files[0], 8, data[8:12])
				release = lib.HoldWindowWarmup()
			}
			defer release()
			awaitWarmEvent(t, interrupted)
			time.Sleep(2 * windowWarmPoll)
			if got := source.attempts(); !slices.Equal(got, []string{"part2@test", "part3@test"}) {
				t.Fatalf("requests while paused: %v", got)
			}
			release()
			stats := awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed == 1 })
			if stats.Canceled != 1 || stats.Pauses != 1 || stats.FetchStarts != 4 ||
				!slices.Equal(source.attempts(), []string{"part2@test", "part3@test", "part3@test", "part4@test"}) {
				t.Fatalf("resume discarded completed bytes: %+v, %v", stats, source.attempts())
			}
			lib.StopWindowWarmup()
			before := polls.Load()
			time.Sleep(2 * windowWarmPoll)
			if polls.Load() != before {
				t.Fatal("stop left a busy callback running")
			}
		})
	}
}

func TestWindowWarmupCoalescesOverlappingEdges(t *testing.T) {
	const stride = 1 << 20
	source, nzb, data := warmDirectFixture(6*stride+13, stride)
	store := newWarmStore(true)
	lib := openWindowLibrary(t, t.TempDir(), source, store, nil)
	startWarm(t, lib, nil)
	rel, err := lib.Add(t.Context(), nzb)
	if err != nil {
		t.Fatal(err)
	}
	stats := awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed == 1 })
	if stats.FetchStarts != 5 || stats.EstimatedBytes != 5*stride {
		t.Fatalf("overlap fetched the same article more than once: %+v", stats)
	}
	for side, target := range startupWindows(rel.Files[0]) {
		offset, got, ok := store.Load(t.Context(), rel.Files[0].windowKeys[side])
		if !ok || offset != target.start || !bytes.Equal(got, data[target.start:target.end]) {
			t.Fatalf("incorrect cached overlap on side %d", side)
		}
	}
}

func TestWindowWarmupEncryptedArchivesStoreOnlyPackedBytes(t *testing.T) {
	for _, version := range []int{4, 5} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			video := taggedArchiveVideo(".mkv")
			fixture := rar4EncryptedTestVolumes
			if version == 5 {
				fixture = rar5EncryptedTestVolumes
			}
			volumes, member := fixture(t, video, true)
			ciphertext := sealRARTestBytes(t, member, video)
			rawSource, raw := fixtureVolumeNZBWithStride(volumes, 1024)
			source := &warmSourceFixture{stubSource: rawSource}
			nzb := []byte(strings.Replace(passwordTagged(string(raw)), ignoredPassword, rarTestPassword, 1))
			store := newWarmStore(true)
			dir := t.TempDir()
			key := syntheticWrappingKey(20)
			lib := openWindowLibrary(t, dir, source, store, key)
			startWarm(t, lib, nil)
			wrong := []byte(strings.Replace(string(nzb), rarTestPassword, "invalid fixture", 1))
			if _, err := lib.Add(t.Context(), wrong); err == nil || lib.WindowWarmStats().Enqueued != 0 {
				t.Fatalf("wrong archive password queued fill: %v", err)
			}
			rel, err := lib.Add(t.Context(), nzb)
			if err != nil {
				t.Fatal(err)
			}
			awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed == 1 })
			lib.StopWindowWarmup()
			file := rel.Files[0]
			offset, got, ok := store.Load(t.Context(), file.windowKeys[windowHead])
			if !ok || offset != 0 || !bytes.Equal(got, ciphertext) {
				t.Fatal("filled archive cache differs from original packed bytes")
			}
			for _, unusable := range [][]byte{nil, syntheticWrappingKey(21)} {
				restarted := openWindowLibrary(t, dir, source, store, unusable)
				startWarm(t, restarted, nil)
				if restarted.Get(rel.ID) != nil || restarted.WindowWarmStats().Enqueued != 0 {
					t.Fatal("locked archive became visible or queued")
				}
			}
			requireWindowRead(t, lib, file, 13, video[13:49])
		})
	}
}

func TestWindowWarmupBoundedPauseQueueAndFailure(t *testing.T) {
	for _, test := range []struct {
		name      string
		capacity  bool
		reject    int64
		size      int
		wantFail  bool
		wantStart uint64
	}{
		{"full", false, 0, 20, false, 0},
		{"save failure", true, 5, 20, true, 3},
		{"tiny parts", true, 0, 4 * (windowWarmParts + 10), false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			source, nzb, _ := warmDirectFixture(test.size, 4)
			store := newWarmStore(test.capacity)
			store.reject = test.reject
			lib := openWindowLibrary(t, t.TempDir(), source, store, nil)
			startWarm(t, lib, nil)
			rel, err := lib.Add(t.Context(), nzb)
			if err != nil {
				t.Fatal(err)
			}
			stats := awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Skipped+s.Failed == 1 })
			if (stats.Failed != 0) != test.wantFail || stats.FetchStarts != test.wantStart || lib.Get(rel.ID) == nil {
				t.Fatalf("optional failure changed admission or traffic: %+v", stats)
			}
		})
	}

	source, nzb, _ := warmDirectFixture(20, 4)
	lib := openWindowLibrary(t, t.TempDir(), source, newWarmStore(true), nil)
	startWarm(t, lib, nil)
	release := lib.HoldWindowWarmup()
	defer release()
	refs := make([]*File, 2*windowWarmQueue)
	for i := range refs {
		refs[i] = &File{}
	}
	lib.enqueueWindows(refs)
	if _, err := lib.Add(t.Context(), nzb); err != nil {
		t.Fatal(err)
	}
	if stats := lib.WindowWarmStats(); stats.Queued > windowWarmQueue || stats.Dropped < windowWarmQueue || stats.FetchStarts != 0 {
		t.Fatalf("queue exceeded its limit or advanced during hold: %+v", stats)
	}
	lib.StopWindowWarmup()
	if stats := lib.WindowWarmStats(); stats.Queued != 0 || stats.Inflight || stats.Paused {
		t.Fatalf("shutdown left queued or active work: %+v", stats)
	}

	source, _, _ = warmDirectFixture(20, 4)
	lib = openWindowLibrary(t, t.TempDir(), source, &memoryWindowStore{}, nil)
	if lib.StartWindowWarmup(nil) {
		t.Fatal("store without a capacity check enabled speculation")
	}
}

func TestWindowWarmupInvalidArticleAndActiveDeadline(t *testing.T) {
	for _, stall := range []bool{false, true} {
		t.Run(fmt.Sprint(stall), func(t *testing.T) {
			source, _, _ := warmDirectFixture(20, 4)
			file := &File{Size: 20, spans: []span{{Size: 20, Stride: 4, Length: 20,
				IDs: []string{"part1@test", "part2@test", "part3@test", "part4@test", "part5@test"}}}}
			setWindowKeys([]*File{file}, [32]byte{})
			st := source.articles["part2@test"]
			st.Part = 3
			source.articles["part2@test"] = st
			if stall {
				source.block = func(ctx context.Context, _ string) error {
					<-ctx.Done()
					return ctx.Err()
				}
			}
			store := newWarmStore(true)
			owner := &windowWarmer{store: store, capacity: store, fetcher: source, ctx: t.Context()}
			f := &windowFill{worker: owner, file: file}
			err := owner.runFill(f, 80*time.Millisecond)
			expected := ErrUnsupported
			if stall {
				expected = context.DeadlineExceeded
			}
			if !errors.Is(err, expected) || len(store.entries) != 0 {
				t.Fatalf("invalid or timed-out article was retained: %v", err)
			}
		})
	}
}

func TestWindowWarmupWaitsForEndpointAttemptToExit(t *testing.T) {
	source, nzb, _ := warmDirectFixture(20, 4)
	store := newWarmStore(true)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	store.firstSave = func() {
		once.Do(func() {
			close(started)
			<-release
		})
	}
	lib := openWindowLibrary(t, t.TempDir(), source, store, nil)
	startWarm(t, lib, nil)
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	added := make(chan error, 1)
	go func() {
		_, err := lib.Add(t.Context(), nzb)
		added <- err
	}()
	awaitWarmEvent(t, started)
	if err := awaitWarmEvent(t, added); err != nil {
		t.Fatal(err)
	}
	if stats := lib.WindowWarmStats(); stats.Enqueued != 0 || stats.FetchStarts != 0 {
		t.Fatalf("warmup raced endpoint save attempt: %+v", stats)
	}
	unblock.Do(func() { close(release) })
	awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed == 1 })
}

func TestProviderWindowLaneLetsPlaybackTakeOverSameID(t *testing.T) {
	started := make(chan string, 8)
	release := make(chan struct{})
	addr, roots, requests := articleServerWithGate(t, started, release)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	type result struct {
		err     error
		started bool
	}
	warm := make(chan result, 1)
	go func() {
		_, fetched, err := p.fetchWindow(t.Context(), "ok@test", 4)
		warm <- result{err, fetched}
	}()
	if got := awaitWarmEvent(t, started); got != "BODY <ok@test>" {
		t.Fatalf("unexpected warmup request %q", got)
	}
	p.Prefetch("single@test")
	if _, fetched, err := p.fetchWindow(t.Context(), "single@test", 4); fetched || !errors.Is(err, errWindowBusy) {
		t.Fatalf("multiple speculative fetches: %v, %v", fetched, err)
	}
	gotPlayback := make(chan error, 1)
	go func() {
		article, err := p.FetchPlayback(t.Context(), "ok@test")
		if err == nil && string(article.Data) != "abcd" {
			err = errors.New("playback bytes changed")
		}
		gotPlayback <- err
	}()
	if got := awaitWarmEvent(t, warm); !got.started || !errors.Is(got.err, errWindowPaused) {
		t.Fatalf("playback did not cancel its same-ID speculative request: %+v", got)
	}
	if got := awaitWarmEvent(t, started); got != "BODY <ok@test>" {
		t.Fatalf("speculative hint consumed playback capacity: %q", got)
	}
	close(release)
	if err := awaitWarmEvent(t, gotPlayback); err != nil {
		t.Fatal(err)
	}
	if _, fetched, err := p.fetchWindow(t.Context(), "head@test", 3); !fetched || err == nil {
		t.Fatalf("window fetch accepted oversized decoded payload: %v, %v", fetched, err)
	}
	if requests.Load() != 3 {
		t.Fatalf("wrong number of BODY requests: %d", requests.Load())
	}
}

func TestWindowWarmupLeavesMiddleUnfetchedAndAlignsEncryptedTail(t *testing.T) {
	const stride = 1 << 20
	source, nzb, _ := warmDirectFixture(12*stride+13, stride)
	lib := openWindowLibrary(t, t.TempDir(), source, newWarmStore(true), nil)
	startWarm(t, lib, nil)
	if _, err := lib.Add(t.Context(), nzb); err != nil {
		t.Fatal(err)
	}
	stats := awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed == 1 })
	want := []string{"part2@test", "part3@test", "part4@test", "part9@test", "part10@test", "part11@test", "part12@test"}
	if stats.EstimatedBytes != 7*stride || !slices.Equal(source.attempts(), want) {
		t.Fatalf("warmup fetched the unselected middle: %+v", stats)
	}
	file := &File{Size: 12*stride + 17, crypt: &archiveKey{}}
	ends := startupWindows(file)
	if ends[windowTail] != (windowRange{8 * stride, 12*stride + WindowTailExtra}) ||
		ends[windowTail].size() != MaxWindowBytes+WindowTailExtra ||
		!validStoredWindow(file, windowTail, ends[windowTail].start, ends[windowTail].size()) {
		t.Fatalf("wrong CBC predecessor or packed EOF: %+v", ends)
	}
}

func TestWindowWarmupShutdownCancelsAndJoinsActiveFetch(t *testing.T) {
	source, nzb, _ := warmDirectFixture(20, 4)
	started := make(chan struct{})
	source.block = func(ctx context.Context, _ string) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}
	store := newWarmStore(true)
	lib := openWindowLibrary(t, t.TempDir(), source, store, nil)
	var busyChecks atomic.Uint64
	startWarm(t, lib, func() bool { busyChecks.Add(1); return false })
	rel, err := lib.Add(t.Context(), nzb)
	if err != nil {
		t.Fatal(err)
	}
	awaitWarmEvent(t, started)
	closed := make(chan struct{})
	go func() {
		lib.StopWindowWarmup()
		close(closed)
	}()
	awaitWarmEvent(t, closed)
	checks := busyChecks.Load()
	time.Sleep(2 * windowWarmPoll)
	if stats := lib.WindowWarmStats(); stats.FetchStarts != 1 || stats.Canceled != 1 || stats.Completed != 0 ||
		stats.Inflight || stats.Queued != 0 || busyChecks.Load() != checks {
		t.Fatalf("stop left work or callbacks active: %+v", stats)
	}
	if _, got, _ := store.Load(t.Context(), rel.Files[0].windowKeys[windowHead]); len(got) != 4 {
		t.Fatal("canceled fill replaced the original endpoint")
	}
}

func TestProviderWindowLaneLetsDifferentColdPlaybackProceed(t *testing.T) {
	const wait = time.Second
	started := make(chan string, 2)
	respond := make(chan struct{})
	addr, roots, requests := articleServerWithGate(t, started, respond)
	p, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	closeProvider := sync.OnceValue(p.Close)
	t.Cleanup(func() { _ = closeProvider() })

	warm := make(chan error, 1)
	go func() {
		_, fetched, err := p.fetchWindow(t.Context(), "stall@test", 4)
		if !fetched {
			err = errors.New("stalled warm request did not start")
		}
		warm <- err
	}()
	if got := awaitWarmEvent(t, started); got != "BODY <stall@test>" {
		t.Fatalf("unexpected warmup request %q", got)
	}
	// The fixture consumes the gate, then leaves stall@test unanswered.
	respond <- struct{}{}
	select {
	case err := <-warm:
		t.Fatalf("warm transfer returned before the foreground demand: %v", err)
	default:
	}

	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	demand := make(chan error, 1)
	playStarted := time.Now()
	go func() {
		article, err := p.FetchPlayback(ctx, "head@test")
		if err == nil && (string(article.Data) != "\x1a\x45\xdf\xa3" || article.Begin != 0 || article.Part != 1) {
			err = errors.New("unexpected foreground article")
		}
		demand <- err
	}()
	select {
	case got := <-started:
		if got != "BODY <head@test>" {
			t.Fatalf("unexpected foreground request %q", got)
		}
	case <-ctx.Done():
		t.Fatal("cold playback did not reach the TLS peer while the warm transfer stalled")
	}
	select {
	case respond <- struct{}{}:
	case <-ctx.Done():
		t.Fatal("cold playback did not receive its response gate")
	}
	if err := awaitWarmEvent(t, demand); err != nil {
		t.Fatal(err)
	}
	playElapsed := time.Since(playStarted)
	if err := awaitWarmEvent(t, warm); !errors.Is(err, errWindowPaused) {
		t.Fatalf("unrelated foreground request did not cancel warm transfer: %v", err)
	}

	p.mu.Lock()
	released := p.warming == nil && p.nonPlayback == 0 && !p.active["stall@test"]
	p.mu.Unlock()
	if !released || requests.Load() != 2 {
		t.Fatalf("warm reservation leaked or the peer received extra requests: released=%v requests=%d", released, requests.Load())
	}

	closed := make(chan error, 1)
	closeStarted := time.Now()
	go func() { closed <- closeProvider() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(wait):
		t.Fatal("provider shutdown waited on the unanswered warm BODY")
	}
	t.Logf("cold playback %s, provider shutdown %s", playElapsed, time.Since(closeStarted))
}

type windowSaveObservation struct {
	size int
	wait time.Duration
}

type observedWindowStore struct {
	*warmStoreFixture
	observations chan windowSaveObservation
	beforeSave   func(context.Context, int) bool
}

func (s *observedWindowStore) Save(ctx context.Context, key [32]byte, offset int64, data []byte) bool {
	deadline, _ := ctx.Deadline()
	s.observations <- windowSaveObservation{len(data), time.Until(deadline)}
	if !s.beforeSave(ctx, len(data)) {
		return false
	}
	return s.warmStoreFixture.Save(ctx, key, offset, data)
}

func TestWindowWarmupBackgroundSaveDeadline(t *testing.T) {
	for _, succeed := range []bool{false, true} {
		t.Run(fmt.Sprint(succeed), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				source, nzb, _ := warmDirectFixture(20, 4)
				store := &observedWindowStore{
					warmStoreFixture: newWarmStore(true),
					observations:     make(chan windowSaveObservation, 3),
					beforeSave: func(ctx context.Context, size int) bool {
						if size == 4 {
							return true
						}
						select {
						case <-ctx.Done():
							return false
						case <-time.After(410 * time.Millisecond):
							return succeed
						}
					},
				}
				lib := openWindowLibrary(t, dir, source, store, nil)
				startWarm(t, lib, nil)
				release, err := lib.Add(t.Context(), nzb)
				if err != nil {
					t.Fatal(err)
				}
				stats := awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed+s.Failed == 1 })
				for _, want := range []windowSaveObservation{{4, 250 * time.Millisecond}, {4, 250 * time.Millisecond}, {20, time.Second}} {
					if got := awaitWarmEvent(t, store.observations); got != want {
						t.Fatalf("Save deadline = %+v, want %+v", got, want)
					}
				}
				_, stored, _ := store.Load(t.Context(), release.Files[0].windowKeys[windowHead])
				if lib.Get(release.ID) != release || (stats.Completed == 1) != succeed ||
					(stats.Failed == 1) == succeed || (len(stored) == 20) != succeed {
					t.Fatalf("slow Save reported incorrect result: %+v, %d cached bytes", stats, len(stored))
				}
			})
		})
	}
}

func TestWindowWarmupSaveRespectsEarlierActiveDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source, _, _ := warmDirectFixture(20, 4)
		file := &File{Size: 20, spans: []span{{Size: 20, Stride: 4, Length: 20,
			IDs: []string{"part1@test", "part2@test", "part3@test", "part4@test", "part5@test"}}}}
		setWindowKeys([]*File{file}, [32]byte{})
		store := &observedWindowStore{
			warmStoreFixture: newWarmStore(true),
			observations:     make(chan windowSaveObservation, 1),
			beforeSave: func(ctx context.Context, _ int) bool {
				<-ctx.Done()
				return false
			},
		}
		worker := &windowWarmer{store: store, capacity: store, fetcher: source, ctx: t.Context()}
		fill := &windowFill{worker: worker, file: file}
		if err := worker.runFill(fill, 150*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("earlier active deadline returned %v", err)
		}
		if got := awaitWarmEvent(t, store.observations); got != (windowSaveObservation{20, 150 * time.Millisecond}) {
			t.Fatalf("earlier active deadline did not cap Save: %+v", got)
		}
	})
}

func TestWindowWarmupStalledSaveCancellationAndJoin(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(fmt.Sprint(shutdown), func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				source, nzb, _ := warmDirectFixture(20, 4)
				started, unblocked := make(chan struct{}), make(chan struct{})
				canceled := make(chan error, 1)
				var first atomic.Bool
				store := &observedWindowStore{
					warmStoreFixture: newWarmStore(true),
					observations:     make(chan windowSaveObservation, 4),
					beforeSave: func(ctx context.Context, size int) bool {
						if size == 4 || !first.CompareAndSwap(false, true) {
							return true
						}
						close(started)
						<-ctx.Done()
						canceled <- context.Cause(ctx)
						<-unblocked
						return false
					},
				}
				lib := openWindowLibrary(t, dir, source, store, nil)
				startWarm(t, lib, nil)
				var allow sync.Once
				defer allow.Do(func() { close(unblocked) })
				if _, err := lib.Add(t.Context(), nzb); err != nil {
					t.Fatal(err)
				}
				awaitWarmEvent(t, started)
				if shutdown {
					stopped := make(chan struct{})
					go func() { lib.StopWindowWarmup(); close(stopped) }()
					if err := awaitWarmEvent(t, canceled); !errors.Is(err, context.Canceled) {
						t.Fatalf("shutdown Save cancellation = %v", err)
					}
					synctest.Wait()
					select {
					case <-stopped:
						t.Fatal("StopWindowWarmup returned while Save was still running")
					default:
					}
					allow.Do(func() { close(unblocked) })
					awaitWarmEvent(t, stopped)
					if stats := lib.WindowWarmStats(); stats.Completed != 0 || stats.Canceled != 1 || stats.Inflight {
						t.Fatalf("stalled write became a success or leaked a worker: %+v", stats)
					}
					return
				}
				release := lib.HoldWindowWarmup()
				defer release()
				if err := awaitWarmEvent(t, canceled); !errors.Is(err, errWindowPaused) {
					t.Fatalf("foreground Save cancellation = %v", err)
				}
				allow.Do(func() { close(unblocked) })
				awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Pauses == 1 })
				release()
				if stats := awaitWarm(t, lib, func(s WindowWarmStats) bool { return s.Completed == 1 }); stats.FetchStarts != 3 {
					t.Fatalf("resumed Save refetched verified data: %+v", stats)
				}
			})
		})
	}
}
