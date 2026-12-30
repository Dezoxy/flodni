package usenet

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const (
	windowWarmQueue       = 128
	windowWarmPoll        = 50 * time.Millisecond
	windowWarmQuiet       = 250 * time.Millisecond
	windowWarmTime        = 20 * time.Second
	windowWarmSaveTimeout = time.Second
	windowWarmParts       = 128
	windowWarmBytes       = 32 << 20
)

var (
	errWindowBusy    = errors.New("Usenet window maintenance busy")
	errWindowPaused  = errors.New("Usenet window warmup paused")
	errWindowSkipped = errors.New("Usenet window warmup skipped")
)

type windowCapacity interface {
	CanSave(ctx context.Context, key [32]byte, offset, length int64) bool
}

type windowFetcher interface {
	fetchWindow(context.Context, string, int) (Article, bool, error)
}

// WindowWarmStats reports aggregate work for new imports only. EstimatedBytes
// charges every attempted transfer by its manifest part size. FetchedBytes
// counts only decoded payloads returned successfully by the provider.
type WindowWarmStats struct {
	Queued         int64  `json:"queued"`
	Inflight       bool   `json:"inflight"`
	Paused         bool   `json:"paused"`
	Enqueued       uint64 `json:"enqueued"`
	Dropped        uint64 `json:"dropped"`
	Completed      uint64 `json:"completed"`
	Skipped        uint64 `json:"skipped"`
	Failed         uint64 `json:"failed"`
	Pauses         uint64 `json:"pauses"`
	Canceled       uint64 `json:"canceled"`
	FetchStarts    uint64 `json:"fetch_starts"`
	EstimatedBytes uint64 `json:"estimated_bytes"`
	FetchedBytes   uint64 `json:"fetched_bytes"`
}

type windowWarmer struct {
	library  *Library
	store    WindowStore
	capacity windowCapacity
	fetcher  windowFetcher
	busy     func() bool
	ctx      context.Context
	stop     context.CancelFunc
	done     chan struct{}
	queue    chan *File

	mu     sync.Mutex
	holds  int
	quiet  time.Time
	active context.CancelCauseFunc

	inflight  atomic.Bool
	paused    atomic.Bool
	enqueued  atomic.Uint64
	dropped   atomic.Uint64
	completed atomic.Uint64
	skipped   atomic.Uint64
	failed    atomic.Uint64
	pauses    atomic.Uint64
	canceled  atomic.Uint64
	starts    atomic.Uint64
	estimated atomic.Uint64
	fetched   atomic.Uint64
}

// StartWindowWarmup enables one optional worker. It considers only future
// successful imports, and requires a store that can check write capacity.
func (l *Library) StartWindowWarmup(busy func() bool) bool {
	capacity, hasCapacity := l.windowStore.(windowCapacity)
	fetcher, hasFetcher := l.source.(windowFetcher)
	if !hasCapacity || !hasFetcher {
		return false
	}
	ctx, stop := context.WithCancel(context.Background())
	w := &windowWarmer{library: l, store: l.windowStore, capacity: capacity, fetcher: fetcher, busy: busy,
		ctx: ctx, stop: stop, done: make(chan struct{}), queue: make(chan *File, windowWarmQueue)}
	if !l.windowWarm.CompareAndSwap(nil, w) {
		stop()
		return false
	}
	go w.run()
	return true
}

// StopWindowWarmup cancels the worker and joins it before provider shutdown.
func (l *Library) StopWindowWarmup() {
	if w := l.windowWarm.Load(); w != nil {
		w.mu.Lock()
		w.stop()
		w.mu.Unlock()
		<-w.done
	}
}

// HoldWindowWarmup suspends optional work during playback or admission. The
// caller releases the hold once, after its foreground activity ends.
func (l *Library) HoldWindowWarmup() func() {
	w := l.windowWarm.Load()
	if w == nil {
		return func() {}
	}
	w.mu.Lock()
	w.holds++
	if w.active != nil {
		w.active(errWindowPaused)
	}
	w.mu.Unlock()
	return sync.OnceFunc(func() {
		w.mu.Lock()
		w.holds--
		w.quiet = time.Now().Add(windowWarmQuiet)
		w.mu.Unlock()
	})
}

func (l *Library) WindowWarmStats() WindowWarmStats {
	w := l.windowWarm.Load()
	if w == nil {
		return WindowWarmStats{}
	}
	w.mu.Lock()
	held := w.holds != 0 || time.Now().Before(w.quiet)
	w.mu.Unlock()
	return WindowWarmStats{
		Queued: int64(len(w.queue)), Inflight: w.inflight.Load(),
		Paused:   w.ctx.Err() == nil && (w.paused.Load() || held),
		Enqueued: w.enqueued.Load(), Dropped: w.dropped.Load(), Completed: w.completed.Load(),
		Skipped: w.skipped.Load(), Failed: w.failed.Load(), Pauses: w.pauses.Load(),
		Canceled: w.canceled.Load(), FetchStarts: w.starts.Load(), EstimatedBytes: w.estimated.Load(),
		FetchedBytes: w.fetched.Load(),
	}
}

func (l *Library) enqueueWindows(files []*File) {
	w := l.windowWarm.Load()
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctx.Err() != nil {
		return
	}
	for _, file := range files {
		select {
		case w.queue <- file:
			w.enqueued.Add(1)
		default:
			w.dropped.Add(1)
		}
	}
}

func (w *windowWarmer) run() {
	defer func() {
		for len(w.queue) != 0 {
			<-w.queue
		}
		close(w.done)
	}()
	for w.ctx.Err() == nil {
		select {
		case <-w.ctx.Done():
			return
		case file := <-w.queue:
			w.inflight.Store(true)
			w.warm(file)
			w.inflight.Store(false)
			w.paused.Store(false)
		}
	}
}

func (w *windowWarmer) warm(file *File) {
	fill := windowFill{worker: w, file: file}
	left := windowWarmTime
	for left > 0 && w.ctx.Err() == nil {
		w.mu.Lock()
		held := w.holds != 0 || time.Now().Before(w.quiet)
		w.mu.Unlock()
		if held || w.busy != nil && w.busy() {
			w.paused.Store(true)
			if !w.wait(windowWarmQuiet) {
				return
			}
			continue
		}
		start := time.Now()
		err := w.runFill(&fill, left)
		left -= time.Since(start)
		if w.ctx.Err() != nil {
			if err != nil {
				w.canceled.Add(1)
			}
			return
		}
		switch {
		case err == nil:
			w.completed.Add(1)
			return
		case errors.Is(err, errWindowSkipped):
			w.skipped.Add(1)
			return
		case errors.Is(err, errWindowPaused):
			fill.recheck = true
			w.canceled.Add(1)
			w.pauses.Add(1)
			w.paused.Store(true)
		case errors.Is(err, errWindowBusy):
			left -= windowWarmPoll
		default:
			w.failed.Add(1)
			return
		}
		if !w.wait(windowWarmPoll) {
			return
		}
	}
	if w.ctx.Err() == nil {
		w.failed.Add(1)
	}
}

func (w *windowWarmer) wait(wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-w.ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *windowWarmer) runFill(fill *windowFill, budget time.Duration) error {
	w.mu.Lock()
	if w.holds != 0 || time.Now().Before(w.quiet) {
		w.mu.Unlock()
		return errWindowBusy
	}
	timeout, stop := context.WithTimeout(w.ctx, budget)
	ctx, cancel := context.WithCancelCause(timeout)
	w.active = cancel
	w.mu.Unlock()
	var watched chan struct{}
	defer func() {
		cancel(nil)
		stop()
		if watched != nil {
			<-watched
		}
		w.mu.Lock()
		w.active = nil
		w.mu.Unlock()
	}()
	w.paused.Store(false)
	if w.busy != nil {
		if w.busy() {
			return errWindowPaused
		}
		watched = make(chan struct{})
		go func() {
			defer close(watched)
			w.pollBusy(ctx, cancel)
		}()
	}
	err := fill.run(ctx)
	if err != nil && ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

func (w *windowWarmer) pollBusy(ctx context.Context, cancel context.CancelCauseFunc) {
	tick := time.NewTicker(windowWarmPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if ctx.Err() != nil {
				return
			}
			if w.busy() {
				cancel(errWindowPaused)
				return
			}
		}
	}
}
