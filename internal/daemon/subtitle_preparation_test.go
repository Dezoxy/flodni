package daemon

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"flodni/internal/gostorm/torr"
)

func TestSubtitlePreparationResumesAcrossReadDeadlines(t *testing.T) {
	fe := useEngineReadPath(t)
	prefix, trackType := subtitleViewFixture(t)
	tracks := bytes.Index(prefix, []byte{0x16, 0x54, 0xae, 0x6b})
	// Each size-declared Cluster spans its own boundary region. The extended
	// walk must reach a second Tracks element after the distant Clusters.
	cluster := []byte{0x1f, 0x43, 0xb6, 0x75, 0x24, 0, 0} // 256 KiB payload
	clusterSize := len(cluster) + (256 << 10)
	clusterAt := func(i int) int64 { return int64(len(prefix) + i*clusterSize) }
	lateTracks := int(clusterAt(24))
	data := make([]byte, lateTracks+len(prefix)-tracks)
	copy(data, prefix)
	for i := range 24 {
		copy(data[clusterAt(i):], cluster)
	}
	copy(data[lateTracks:], prefix[tracks:])
	fakeReadInner(t, data, 1)

	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	first, second, partial := clusterAt(18), clusterAt(20), clusterAt(22)
	var mu sync.Mutex
	fetches := make(map[int64]int)
	var dirtyRetry bool
	var reading atomic.Bool
	unexpectedFetch := make(chan int64, 1)
	fe.blockContextFn = func(ctx context.Context, _ string, _ int, off int64, p []byte) (int, error) {
		if !torr.RequiresVerifiedDemand(ctx) {
			t.Error("preparation fetched metadata without verification")
			return 0, errors.New("unverified metadata request")
		}
		if !reading.Load() {
			select {
			case unexpectedFetch <- off:
			default:
			}
		}
		mu.Lock()
		fetches[off]++
		count := fetches[off]
		if off == partial && count == 2 {
			dirtyRetry = p[0] != 0
		}
		mu.Unlock()
		if count == 1 {
			switch off {
			case first, second:
				<-ctx.Done()
				return 0, ctx.Err()
			case partial:
				p[0] = 0xff
				return 1, errors.New("temporary partial range")
			}
		}
		return copy(p, data[off:]), nil
	}
	open := func() *MkvHandle {
		h := engineHandle("/test/subtitle-resume.mkv", int64(len(data)))
		h.hasSlot.Store(false)
		h.subtitleView = newSubtitleView(mount)
		return h
	}
	awaitingRange := func(h *MkvHandle, expected int64) {
		t.Helper()
		key := h.subtitleTarget()
		cache := &mount.plans
		cache.mu.Lock()
		entry := cache.parked[key]
		parked := entry != nil && entry.Value.(*subtitleParked).preparation.pending.off == expected
		active := cache.active[key] != nil
		cache.mu.Unlock()
		if !parked || active {
			t.Fatalf("preparation did not park without a driver at offset %d", expected)
		}
		select {
		case off := <-unexpectedFetch:
			t.Fatalf("parked preparation fetched offset %d", off)
		default:
		}
	}
	for _, stalledAt := range []int64{first, second} {
		h := open()
		ctx, cancel := context.WithTimeoutCause(t.Context(), 100*time.Millisecond, errFuseReadTimeout)
		reading.Store(true)
		res, errno := h.Read(ctx, make([]byte, 1), int64(trackType))
		reading.Store(false)
		cancel()
		if res != nil || errno != syscall.ETIMEDOUT {
			t.Fatalf("read at caller deadline = %v, %v, want nil, ETIMEDOUT", res, errno)
		}
		h.cancelSubtitleView()
		if len(masterDataSemaphore) != 0 {
			t.Fatal("paused preparation kept a reader slot")
		}
		awaitingRange(h, stalledAt)
	}
	h := open()
	reading.Store(true)
	res, errno := h.Read(t.Context(), make([]byte, 1), int64(trackType))
	reading.Store(false)
	if res != nil || errno != syscall.EIO {
		t.Fatalf("temporary partial range = %v, %v, want nil, EIO", res, errno)
	}
	awaitingRange(h, partial)
	h.cancelSubtitleView()
	h = open()
	lateTrackType := lateTracks + trackType - tracks
	reading.Store(true)
	got := readBytes(t, h, 1, int64(lateTrackType))
	reading.Store(false)
	if got[0] != 0x21 {
		t.Fatalf("resumed preparation projected the late track type as %#x", got[0])
	}
	select {
	case off := <-unexpectedFetch:
		t.Fatalf("parked preparation fetched offset %d", off)
	default:
	}
	mu.Lock()
	defer mu.Unlock()
	for i := range 24 {
		off := clusterAt(i)
		want := 1
		if off == first || off == second || off == partial {
			want = 2
		}
		if fetches[off] != want {
			t.Errorf("Cluster %d fetched %d times, want %d", i, fetches[off], want)
		}
	}
	if dirtyRetry {
		t.Error("partial range contents remained in the buffer on retry")
	}
}

func TestSubtitlePreparationHandsOffAParkedParser(t *testing.T) {
	fe := useEngineReadPath(t)
	data, trackType := subtitleViewFixture(t)
	stallAt := int64(bytes.Index(data, []byte{0x18, 0x53, 0x80, 0x67}))
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	first, owner, alias := engineHandle("/test/subtitle-park.mkv", int64(len(data))),
		engineHandle("/test/subtitle-owner.mkv", int64(len(data))),
		engineHandle("/test/subtitle-alias.mkv", int64(len(data)))
	for _, h := range []*MkvHandle{first, owner, alias} {
		h.subtitleView = newSubtitleView(mount)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	ownerCtx, cancelOwner := context.WithCancel(ctx)
	var readers sync.WaitGroup
	defer func() {
		cancelOwner()
		cancel()
		readers.Wait()
	}()
	resumed := make(chan struct{})
	var magicFetches, retries atomic.Int32
	temporary := errors.New("temporary metadata failure")
	fe.blockContextFn = func(ctx context.Context, _ string, _ int, off int64, p []byte) (int, error) {
		if !torr.RequiresVerifiedDemand(ctx) {
			t.Error("handoff fetched metadata without verification")
			return 0, errors.New("unverified metadata request")
		}
		if off == 0 && len(p) == 4 {
			magicFetches.Add(1)
		}
		if off == stallAt {
			switch retries.Add(1) {
			case 1:
				return 0, temporary
			case 2:
				close(resumed)
				<-ctx.Done()
				return 0, ctx.Err()
			}
		}
		return copy(p, data[off:]), nil
	}
	prepare := func(h *MkvHandle, ctx context.Context) error {
		p, err := h.subtitleView.plan(ctx, h, nil, 0)
		if err == nil {
			out := []byte{data[trackType]}
			p.Apply(out, int64(trackType))
			if out[0] != 0x21 {
				return errors.New("subtitle type was not projected")
			}
		}
		return err
	}
	if err := prepare(first, ctx); !errors.Is(err, temporary) {
		t.Fatalf("first preparation = %v, want temporary failure", err)
	}
	start := func(h *MkvHandle, ctx context.Context) <-chan error {
		result := make(chan error, 1)
		readers.Go(func() { result <- prepare(h, ctx) })
		return result
	}
	await := func(ch <-chan struct{}, what string) {
		t.Helper()
		select {
		case <-ch:
		case <-ctx.Done():
			t.Fatalf("%s did not reach the parked preparation", what)
		}
	}
	ownerResult := start(owner, ownerCtx)
	await(resumed, "owner")
	waiter := &subtitleWaitContext{Context: ctx, waiting: make(chan struct{})}
	aliasResult := start(alias, waiter)
	await(waiter.waiting, "alias")
	cancelOwner()
	if err := <-ownerResult; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled owner = %v, want context cancellation", err)
	}
	if err := <-aliasResult; err != nil {
		t.Fatalf("alias could not complete preparation: %v", err)
	}
	if magicFetches.Load() != 1 || retries.Load() != 3 {
		t.Fatalf("handoff fetched magic %d times and the incomplete range %d times, want 1 and 3", magicFetches.Load(), retries.Load())
	}
}

func TestSubtitlePreparationEvictsAndStopsParkedParsers(t *testing.T) {
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	cache := &mount.plans
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	stopped := make([]chan struct{}, subtitleParkedLimit+1)
	preparations := make([]*subtitlePreparation, len(stopped))
	key := func(i int) subtitleFileKey {
		return subtitleFileKey{hash: testHash, fileID: i, size: 10}
	}
	park := func(i int, prior *subtitlePreparation) {
		t.Helper()
		if preparations[i] == nil {
			stopped[i] = make(chan struct{})
			preparations[i] = &subtitlePreparation{stop: func() { close(stopped[i]) }}
		}
		var got *subtitlePreparation
		cache.plan(ctx, nil, key(i), func(p *subtitlePreparation) subtitleBuild {
			got = p
			return subtitleBuild{
				outcome: &subtitleOutcome{err: errSubtitleRangeTimeout},
				paused:  preparations[i],
			}
		})
		if got != prior {
			t.Fatalf("driver for %v got preparation %p, want %p", key(i), got, prior)
		}
	}
	awaitStop := func(i int) {
		t.Helper()
		select {
		case <-stopped[i]:
		case <-ctx.Done():
			t.Fatalf("preparation %d did not stop", i)
		}
	}
	for i := range subtitleParkedLimit {
		park(i, nil)
	}
	cache.mu.Lock()
	firstEntry := cache.parked[key(0)]
	cache.mu.Unlock()
	park(0, preparations[0])
	cache.expireParked(key(0), firstEntry) // the previous timer can race its replacement
	park(subtitleParkedLimit, nil)
	awaitStop(1)
	cache.mu.Lock()
	entry := cache.parked[key(0)]
	if entry != nil {
		entry.Value.(*subtitleParked).timer.Reset(0)
	}
	cache.mu.Unlock()
	if entry == nil {
		t.Fatal("old expiry removed a reused preparation")
	}
	awaitStop(0)
	mount.cancel()
	for i := 2; i < len(stopped); i++ {
		awaitStop(i)
	}
}

func TestSubtitlePreparationIsolatedByResolvedFile(t *testing.T) {
	mount := newSubtitleMount(true, nil)
	t.Cleanup(mount.cancel)
	cache := &mount.plans
	original := subtitleFileKey{hash: testHash, fileID: 1, size: 100}
	paused := &subtitlePreparation{}
	cache.plan(t.Context(), nil, original, func(*subtitlePreparation) subtitleBuild {
		return subtitleBuild{
			outcome: &subtitleOutcome{err: errSubtitleRangeTimeout},
			paused:  paused,
		}
	})
	for _, key := range []subtitleFileKey{
		{hash: "replacement", fileID: 1, size: 100},
		{hash: testHash, fileID: 2, size: 100},
		{hash: testHash, fileID: 1, size: 101},
		{},
		original,
	} {
		var got *subtitlePreparation
		cache.plan(t.Context(), nil, key, func(p *subtitlePreparation) subtitleBuild {
			got = p
			return subtitleBuild{outcome: &subtitleOutcome{}}
		})
		if (got == paused) != (key == original) {
			t.Fatalf("key %v reused another file's preparation", key)
		}
	}
}

type subtitleDemandProbeEngine struct {
	*fakeEngine
	demandSize int64
}

func (e *subtitleDemandProbeEngine) FetchBlockContext(context.Context, string, int, int64, []byte) (int, error) {
	return 0, errors.New("subtitle metadata needs bounded demand")
}

func (e *subtitleDemandProbeEngine) FetchDemand(ctx context.Context, hash string, fileID int, size, off int64, p []byte) (int, error) {
	e.demandSize = size
	return e.fakeEngine.FetchDemand(ctx, hash, fileID, size, off, p)
}

func TestSubtitlePreparationUsesSizeCheckedDemand(t *testing.T) {
	engine := &subtitleDemandProbeEngine{fakeEngine: useEngineReadPath(t)}
	nativeBridge = engine
	h := engineHandle("/test/subtitle-demand.mkv", 10)
	probe := subtitleProbe{ctx: t.Context(), h: h, hash: h.hash, fileID: h.fileID}
	if n, err := probe.ReadAt(make([]byte, 4), 2); n != 4 || err != nil {
		t.Fatalf("metadata demand = %d, %v, want 4, nil", n, err)
	}
	calls := engine.blockCalls()
	if engine.demandSize != h.size || len(calls) != 1 || calls[0] != (blockCall{h.hash, h.fileID, 2, 4}) {
		t.Fatalf("metadata demand size = %d, calls = %+v", engine.demandSize, calls)
	}
}
