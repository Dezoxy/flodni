package usenet

import (
	"context"
	"errors"
	"math"
	"slices"
	"sync"
	"testing"
	"time"
)

type hintSource struct {
	*stubSource
	hints []string
}

func (s *hintSource) Prefetch(id string) { s.hints = append(s.hints, id) }

func TestPrefetchNextDirect(t *testing.T) {
	s := &hintSource{stubSource: articleFixture()}
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Add(t.Context(), []byte(videoNZB))
	if err != nil {
		t.Fatal(err)
	}
	f := r.Files[0]
	if _, err = l.ReadAt(t.Context(), f, make([]byte, 2), 1); err != nil {
		t.Fatal(err)
	}
	if len(s.hints) != 0 {
		t.Fatal("import or ordinary reads prefetched", s.hints)
	}
	calls := len(s.calls)
	for _, tc := range []struct {
		off  int64
		want string
	}{
		{0, "b@example.invalid"}, {3, "b@example.invalid"}, {4, "c@example.invalid"}, {7, "c@example.invalid"},
	} {
		s.hints = nil
		l.PrefetchNext(f, tc.off)
		if len(s.hints) != 1 || s.hints[0] != tc.want {
			t.Fatalf("offset %d: hints %v", tc.off, s.hints)
		}
	}
	s.hints = nil
	for _, off := range []int64{-1, 8, 9, 10, math.MaxInt64} {
		l.PrefetchNext(f, off)
	}
	l.PrefetchNext(nil, 0)
	(&Library{source: s.stubSource}).PrefetchNext(f, 1)
	if len(s.hints) != 0 || len(s.calls) != calls {
		t.Fatalf("unexpected hints %v or reads %v", s.hints, s.calls)
	}
}

func TestPrefetchNextStoredVolumes(t *testing.T) {
	s := &hintSource{stubSource: articleFixture()}
	l := &Library{source: s}
	// The third article in volume one contains only a footer. The first
	// article in volume two contains only a header.
	f := &File{Size: 10, spans: []span{
		{Size: 12, Stride: 4, IDs: []string{"a@test", "b@test", "footer@test"}, Offset: 1, Length: 7},
		{Size: 8, Stride: 4, IDs: []string{"header@test", "c@test"}, Offset: 4, Length: 3},
	}}
	for _, tc := range []struct {
		off  int64
		want string
	}{
		{2, "b@test"}, {3, "c@test"}, {6, "c@test"},
	} {
		s.hints = nil
		l.PrefetchNext(f, tc.off)
		if len(s.hints) != 1 || s.hints[0] != tc.want {
			t.Fatalf("offset %d: hints %v", tc.off, s.hints)
		}
	}
	s.hints = nil
	l.PrefetchNext(f, 7)
	f.spans[1] = span{}
	l.PrefetchNext(f, 6)
	l.PrefetchNext(f, 7)
	f.spans[0].Stride = 0
	l.PrefetchNext(f, 1)
	if len(s.hints) != 0 || len(s.calls) != 0 {
		t.Fatalf("unresolved span reached source: %v %v", s.hints, s.calls)
	}
}

type contextualHintSource struct {
	*stubSource
	hints  []string
	active string
	kept   bool
}

func (s *contextualHintSource) PrefetchContext(ctx context.Context, id string) {
	if ctx.Err() == nil {
		s.hints = append(s.hints, id)
	}
}

func (s *contextualHintSource) KeepPrefetch(_ context.Context, needs func(string) bool) func() {
	s.kept = needs(s.active)
	return func() { s.kept = false }
}

func TestPrefetchContextSuppressesPartialWarmHeadAndCoveredTail(t *testing.T) {
	source := &contextualHintSource{stubSource: &stubSource{}}
	library := &Library{source: source}
	file := &File{Size: 12, spans: []span{{Size: 12, Stride: 4, Length: 12,
		IDs: []string{"head@test", "middle@test", "tail@test"}}}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	file.windowCoverage[windowHead].Store(7)
	library.PrefetchNextContext(ctx, file, 3) // The next article overlaps the warm head.
	library.PrefetchNextContext(ctx, file, 6) // Current article crosses the warm head.
	if len(source.hints) != 0 {
		t.Fatalf("warm head sent a speculative hint: %v", source.hints)
	}
	library.PrefetchNextContext(ctx, file, 7)
	if !slices.Equal(source.hints, []string{"tail@test"}) {
		t.Fatalf("outside-head demand did not hint once: %v", source.hints)
	}
	source.hints = nil
	file.windowCoverage[windowTail].Store(4)
	library.PrefetchNextContext(ctx, file, 7)
	file.windowCoverage[windowTail].Store(0)
	file.spans[0].Stride = 0
	library.PrefetchNextContext(ctx, file, 7)
	file.spans[0].Stride = 4
	cancel()
	library.PrefetchNextContext(ctx, file, 7)
	if len(source.hints) != 0 || len(source.calls) != 0 {
		t.Fatalf("invalid hints or I/O: %v %v", source.hints, source.calls)
	}
}

func TestPrefetchContextEncryptedOffsets(t *testing.T) {
	source := &contextualHintSource{stubSource: &stubSource{}}
	library := &Library{source: source}
	file := &File{Size: 45, crypt: &archiveKey{}, spans: []span{{Size: 48, Stride: 16, Length: 48,
		IDs: []string{"head@test", "middle@test", "tail@test"}}}}
	file.windowCoverage[windowHead].Store(32)
	library.PrefetchNextContext(t.Context(), file, 18)
	if len(source.hints) != 0 {
		t.Fatal("covered encrypted block started a hint")
	}
	file.windowCoverage[windowHead].Store(31)
	library.PrefetchNextContext(t.Context(), file, 18)
	if !slices.Equal(source.hints, []string{"tail@test"}) {
		t.Fatalf("partially covered encrypted block hinted %v", source.hints)
	}
	source.hints = nil
	file.windowCoverage[windowTail].Store(16)
	library.PrefetchNextContext(t.Context(), file, 18)
	if len(source.hints) != 0 {
		t.Fatal("covered encrypted tail started a hint")
	}

	// A seek into the second block also needs the first block as its IV.
	for _, id := range []string{"head@test", "middle@test", "tail@test"} {
		source.active = id
		release := library.KeepPrefetchForRead(t.Context(), file, 17, 3)
		if source.kept != (id != "tail@test") {
			t.Fatalf("encrypted seek chose wrong packed article: %s", id)
		}
		release()
	}
}

func waitPrefetch(t *testing.T, p *Provider, ready func(*prefetchFlight) bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		ok := ready(p.hint)
		p.mu.Unlock()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("prefetch state did not settle")
		}
		time.Sleep(time.Millisecond)
	}
}

func testPrefetchProvider(t *testing.T) (*Provider, chan string, chan struct{}, func() int32, func() error) {
	t.Helper()
	started, reply := make(chan string, 8), make(chan struct{})
	addr, roots, requests := articleServerWithGate(t, started, reply)
	provider, err := newProvider(t.Context(), addr, "reader", "fixture", DefaultProviderConnections, roots)
	if err != nil {
		t.Fatal(err)
	}
	closeProvider := sync.OnceValue(provider.Close)
	t.Cleanup(func() { _ = closeProvider() })
	return provider, started, reply, requests.Load, closeProvider
}

func TestProviderPrefetchReaderInterests(t *testing.T) {
	p, started, reply, requests, _ := testPrefetchProvider(t)
	defer close(reply)
	first, dropFirst := context.WithCancel(t.Context())
	defer dropFirst()
	second, dropSecond := context.WithCancel(t.Context())
	defer dropSecond()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	p.PrefetchContext(canceled, "single@test")
	p.PrefetchContext(first, "ok@test")
	if got := awaitWarmEvent(t, started); got != "BODY <ok@test>" {
		t.Fatalf("canceled context sent a BODY: %s", got)
	}
	for range 16 {
		p.PrefetchContext(first, "ok@test")
	}
	p.PrefetchContext(second, "ok@test")
	waitPrefetch(t, p, func(h *prefetchFlight) bool { return h != nil && len(h.owners) == 2 })
	dropFirst()
	waitPrefetch(t, p, func(h *prefetchFlight) bool {
		return h != nil && h.ctx.Err() == nil && len(h.owners) == 1
	})
	dropSecond()
	waitPrefetch(t, p, func(h *prefetchFlight) bool { return h == nil })
	p.mu.Lock()
	reservations := p.nonPlayback
	p.mu.Unlock()
	if requests() != 1 || reservations != 0 {
		t.Fatalf("duplicate BODY or leaked reservation: %d / %d", requests(), reservations)
	}
}

func TestProviderPrefetchDemandSurvivesReaderCancellation(t *testing.T) {
	p, started, reply, requests, _ := testPrefetchProvider(t)
	allow := sync.OnceFunc(func() { close(reply) })
	defer allow()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.PrefetchContext(ctx, "ok@test")
	if got := awaitWarmEvent(t, started); got != "BODY <ok@test>" {
		t.Fatalf("unexpected warm request: %s", got)
	}
	got := make(chan error, 1)
	go func() {
		a, err := p.FetchPlayback(t.Context(), "ok@test")
		if err == nil && string(a.Data) != "abcd" {
			err = errors.New("invalid playback bytes")
		}
		got <- err
	}()
	waitPrefetch(t, p, func(h *prefetchFlight) bool { return h != nil && h.demand == 1 })
	cancel()
	waitPrefetch(t, p, func(h *prefetchFlight) bool {
		return h != nil && h.ctx.Err() == nil && len(h.owners) == 0
	})
	allow()
	if err := awaitWarmEvent(t, got); err != nil {
		t.Fatal(err)
	}
	if requests() != 1 {
		t.Fatalf("joined demand sent %d BODYs", requests())
	}
}

func TestLibraryPrefetchSurvivesMatchingSeek(t *testing.T) {
	p, started, reply, requests, _ := testPrefetchProvider(t)
	allow := sync.OnceFunc(func() { close(reply) })
	defer allow()
	l := &Library{source: p}
	f := &File{Size: 8, spans: []span{{Size: 8, Stride: 4, Length: 8, IDs: []string{"head@test", "ok@test"}}}}
	run, cancel := context.WithCancel(t.Context())
	defer cancel()
	l.PrefetchNextContext(run, f, 3)
	if got := awaitWarmEvent(t, started); got != "BODY <ok@test>" {
		t.Fatalf("unexpected hinted article: %s", got)
	}
	release := l.KeepPrefetchForRead(t.Context(), f, 5, 2)
	defer release()
	cancel()
	waitPrefetch(t, p, func(h *prefetchFlight) bool {
		return h != nil && h.ctx.Err() == nil && len(h.owners) == 1 && h.handoffs == 1
	})
	allow()
	requireWindowRead(t, l, f, 5, []byte("bc"))
	if requests() != 1 {
		t.Fatalf("matching seek sent %d BODYs", requests())
	}
}

func TestLibraryPrefetchDropsOnDifferentSeek(t *testing.T) {
	p, started, respond, requests, _ := testPrefetchProvider(t)
	defer close(respond)
	l := &Library{source: p}
	f := &File{Size: 8, spans: []span{{Size: 8, Stride: 4, Length: 8, IDs: []string{"head@test", "stall@test"}}}}
	run, cancel := context.WithCancel(t.Context())
	defer cancel()
	l.PrefetchNextContext(run, f, 3)
	if got := awaitWarmEvent(t, started); got != "BODY <stall@test>" {
		t.Fatalf("unexpected hinted article: %s", got)
	}
	respond <- struct{}{} // The local peer leaves this BODY unanswered.
	release := l.KeepPrefetchForRead(t.Context(), f, 0, 4)
	defer release()
	cancel()
	waitPrefetch(t, p, func(h *prefetchFlight) bool { return h == nil })
	demand := make(chan error, 1)
	go func() {
		buf := make([]byte, 4)
		_, err := l.ReadAt(t.Context(), f, buf, 0)
		if err == nil && string(buf) != "\x1a\x45\xdf\xa3" {
			err = errors.New("invalid playback bytes")
		}
		demand <- err
	}()
	if got := awaitWarmEvent(t, started); got != "BODY <head@test>" {
		t.Fatalf("different seek did not reach foreground TLS connection: %s", got)
	}
	respond <- struct{}{}
	if err := awaitWarmEvent(t, demand); err != nil {
		t.Fatal(err)
	}
	if requests() != 2 {
		t.Fatalf("different seek sent %d BODYs", requests())
	}
}

func TestProviderPrefetchShutdownJoinsOpenReaderInterest(t *testing.T) {
	p, started, reply, requests, closeProvider := testPrefetchProvider(t)
	defer close(reply)
	run, cancel := context.WithCancel(t.Context())
	defer cancel()
	p.PrefetchContext(run, "ok@test")
	if got := awaitWarmEvent(t, started); got != "BODY <ok@test>" {
		t.Fatalf("unexpected hinted article: %s", got)
	}
	closed := make(chan error, 1)
	go func() { closed <- closeProvider() }()
	if err := awaitWarmEvent(t, closed); err != nil {
		t.Fatal(err)
	}
	p.PrefetchContext(run, "single@test")
	cancel()
	waitPrefetch(t, p, func(h *prefetchFlight) bool { return h == nil })
	if requests() != 1 {
		t.Fatalf("shutdown left speculative requests: %d", requests())
	}
}

func TestProviderPrefetchRechecksCanceledOwnerBeforeBody(t *testing.T) {
	p, started, reply, requests, _ := testPrefetchProvider(t)
	defer close(reply)
	run, cancel := context.WithCancel(t.Context())
	hintCtx, cancelHint := context.WithTimeout(p.lifetime, 200*time.Millisecond)
	defer cancelHint()

	p.mu.Lock()
	h := &prefetchFlight{id: "ok@test", ctx: hintCtx, cancel: cancelHint,
		owners: []*prefetchOwner{{done: run.Done()}}}
	p.active[h.id] = true
	p.nonPlayback++
	p.hint = h
	// Model a seek canceling the run after scheduling but before the BODY
	// goroutine launches, with its AfterFunc deliberately still undelivered.
	cancel()
	p.mu.Unlock()
	p.runPrefetch(h)

	waitPrefetch(t, p, func(h *prefetchFlight) bool { return h == nil })
	if requests() != 0 || len(started) != 0 {
		t.Fatal("canceled unstarted hint sent a BODY")
	}
}
