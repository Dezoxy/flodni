package daemon

import (
	"bytes"
	"encoding/json"
	"os"
	"sync"
	"time"
)

type playHistoryWrite func(*os.Root, string, []byte, os.FileMode) error

type playbackHistory struct {
	mu                      sync.Mutex
	state                   playHistoryState
	now                     func() time.Time
	release                 string
	degraded, dirty, closed bool
	changed, stop, done     chan struct{}
}

// Load before exposing the sampler. A failure leaves a process-only history
// and never replaces unrecognized state with an empty file.
func startPlaybackHistory(dir, release string, now func() time.Time, write playHistoryWrite) *playbackHistory {
	if !playRelease.MatchString(release) {
		release = "dev"
	}
	h := &playbackHistory{
		state: playHistoryState{Schema: 1, Daily: []playHistoryDay{}, Incidents: []playHistoryIncident{}},
		now:   now, release: release, changed: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{}),
	}
	root, err := openPlayHistoryRoot(dir)
	if err == nil {
		previous, err := readPlayHistory(root)
		if err == nil {
			if previous == nil {
				go h.run(root, nil, write)
				return h
			}
			if state, ok := decodePlayHistory(previous, now().UTC()); ok {
				h.state = state
				go h.run(root, previous, write)
				return h
			}
		}
		_ = root.Close()
	}
	h.degraded = true
	close(h.done)
	return h
}

func (h *playbackHistory) record(event playHistoryEvent) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	now := h.now().UTC()
	if h.state.future(now) {
		h.degraded = true
		h.state.Clipped = max(h.state.Clipped, now.Format(time.DateOnly))
	} else {
		h.state.add(now, h.release, event)
	}
	h.dirty = true
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

func (h *playbackHistory) close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.stop)
	}
	h.mu.Unlock()
	<-h.done
}

// One writer owns the directory and last published bytes. While it writes,
// any number of updates can collapse into one pending notification.
func (h *playbackHistory) run(root *os.Root, previous []byte, write playHistoryWrite) {
	defer close(h.done)
	defer func() { _ = root.Close() }()
	prune := time.NewTicker(time.Minute)
	defer prune.Stop()
	for {
		h.mu.Lock()
		now := h.now().UTC()
		changed := h.state.prune(now) || h.dirty
		var state playHistoryState
		if changed && h.state.future(now) {
			// Leave the checkpoint intact until the clock catches up.
			h.degraded, h.dirty, changed = true, true, false
		}
		if changed {
			state = h.state.clone()
			h.dirty = false
		}
		closed := h.closed
		h.mu.Unlock()
		if changed {
			raw, err := json.Marshal(state)
			// Recheck before every replacement. An external edit, deletion
			// or unsafe replacement ends disk writes for this process.
			current, readErr := readPlayHistory(root)
			if err != nil || len(raw) > playHistorySize || !state.valid(now) ||
				readErr != nil || !bytes.Equal(current, previous) || write(root, playHistoryName, raw, 0600) != nil {
				h.mu.Lock()
				h.degraded = true
				h.mu.Unlock()
				return
			}
			previous = raw
		}
		if closed {
			return
		}
		select {
		case <-h.changed:
		case <-h.stop:
		case <-prune.C:
		}
	}
}

// An external unmount bypasses the signal shutdown sequence. Fold any
// outstanding confirmations without triggering new session verdicts,
// changing playback holds or waiting on the writer under the play lock.
func (h *playbackHistory) closeAfterUnmount() {
	plays.mu.Lock()
	sessions.Range(func(_, value any) bool {
		value.(*TTFFSession).playMergeLocked()
		return true
	})
	takeAllPlaysLocked()
	plays.mu.Unlock()
	h.close()
}
