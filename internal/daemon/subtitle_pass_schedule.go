package daemon

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

const (
	subtitlePassWakeSpacing = 3 * time.Second
	subtitlePassLiveLimit   = 5
	subtitlePassQuiet       = 2 * time.Second
	subtitlePassWaitPoll    = 100 * time.Millisecond
	subtitlePassRetryDelay  = time.Second
	subtitlePassPieceRate   = 12_500_000 // 100 Mbit/s
	subtitlePassViewingRate = 1 << 20
)

const (
	subtitlePassWaitNone = iota
	subtitlePassWaitPlayback
	subtitlePassWaitImport
	subtitlePassWaitWarmer
	subtitlePassWaitRate
	subtitlePassWaitWake
	subtitlePassWaitLive
	subtitlePassWaitEngine
	subtitlePassWaitRetry
	subtitlePassWaitCount
)

var subtitlePassWaitNames = [subtitlePassWaitCount]string{
	"", "playback", "import", "warmer", "piece_rate", "wake_rate", "live_limit", "engine_busy", "retry",
}

var (
	errSubtitlePassWaitWake = errors.New("maintenance activation must wait")
	errSubtitlePassWaitRate = errors.New("maintenance piece grant must wait")
)

type subtitlePassSchedulingStatus struct {
	Waiting        string           `json:"waiting,omitempty"`
	Waits          map[string]int64 `json:"waits"`
	WaitMS         map[string]int64 `json:"wait_ms"`
	Activations    int64            `json:"activations"`
	Existing       int64            `json:"existing"`
	Timeouts       int64            `json:"timeouts"`
	SourceDeferred int64            `json:"source_deferred"`
}

type subtitlePassActivity struct {
	count   atomic.Int32
	last    atomic.Int64
	start   time.Time
	changed chan<- struct{}
}

func (a *subtitlePassActivity) enter() {
	if a.count.Add(1) == 1 {
		a.signal()
	}
}

func (a *subtitlePassActivity) leave() {
	a.note()
	if a.count.Add(-1) == 0 {
		a.signal()
	}
}

func (a *subtitlePassActivity) note() {
	now := int64(time.Since(a.start)) + 1
	for old := a.last.Load(); now > old; old = a.last.Load() {
		if a.last.CompareAndSwap(old, now) {
			return
		}
	}
}

func (a *subtitlePassActivity) signal() {
	select {
	case a.changed <- struct{}{}:
	default:
	}
}

func (a *subtitlePassActivity) busy(now time.Time) bool {
	if a.count.Load() != 0 {
		return true
	}
	last := a.last.Load()
	return last > 0 && now.Sub(a.start)-time.Duration(last-1) < subtitlePassQuiet
}

// Only a mounted, enabled feature publishes a schedule. The foreground code
// never waits for the maintenance worker or acquires its locks.
var activeSubtitlePassSchedule atomic.Pointer[subtitlePassSchedule]

func beginSubtitlePassForeground() *subtitlePassSchedule {
	if s := activeSubtitlePassSchedule.Load(); s != nil {
		s.foreground.enter()
		s.urgent.enter()
		return s
	}
	return nil
}

func (s *subtitlePassSchedule) leave() {
	s.urgent.leave()
	s.foreground.leave()
}

func noteSubtitlePassPressure() {
	if s := activeSubtitlePassSchedule.Load(); s != nil {
		s.foreground.note()
		s.urgent.note()
		s.urgent.signal()
	}
}

func beginSubtitlePassImport() func() {
	if s := activeSubtitlePassSchedule.Load(); s != nil {
		s.importing.enter()
		return s.importing.leave
	}
	return func() {}
}

// One worker alone owns rates and live generations. The fields shared with
// status and foreground callbacks are atomic.
type subtitlePassSchedule struct {
	foreground, urgent, importing subtitlePassActivity
	peerPhase, steady             atomic.Bool
	changed                       chan struct{}
	piece                         *rate.Limiter
	nextWake                      time.Time
	live                          [subtitlePassLiveLimit]subtitlePassActivation
	viewerOwns                    func(string) bool
	waiting                       atomic.Uint32
	waits                         [subtitlePassWaitCount]atomic.Int64
	waitNS                        [subtitlePassWaitCount]atomic.Int64
	activations, existing         atomic.Int64
	timeouts, deferred            atomic.Int64
}

func newSubtitlePassSchedule() *subtitlePassSchedule {
	s := &subtitlePassSchedule{
		changed: make(chan struct{}, 1),
		piece:   rate.NewLimiter(subtitlePassPieceRate, subtitleLocalPieceBytes),
	}
	now := time.Now()
	s.foreground.start, s.foreground.changed = now, s.changed
	s.urgent.start, s.urgent.changed = now, s.changed
	s.importing.start, s.importing.changed = now, s.changed
	return s
}

func (s *subtitlePassSchedule) status() subtitlePassSchedulingStatus {
	if s == nil {
		return subtitlePassSchedulingStatus{}
	}
	result := subtitlePassSchedulingStatus{
		Waiting: subtitlePassWaitNames[s.waiting.Load()],
		Waits:   make(map[string]int64), WaitMS: make(map[string]int64),
		Activations: s.activations.Load(), Existing: s.existing.Load(),
		Timeouts: s.timeouts.Load(), SourceDeferred: s.deferred.Load(),
	}
	for i, name := range subtitlePassWaitNames[1:] {
		result.Waits[name] = s.waits[i+1].Load()
		result.WaitMS[name] = s.waitNS[i+1].Load() / int64(time.Millisecond)
	}
	return result
}

func subtitlePassWaitFor(err error) int {
	switch {
	case errors.Is(err, subtitlePassBusy):
		return subtitlePassWaitPlayback
	case errors.Is(err, subtitlePassImportBusy):
		return subtitlePassWaitImport
	case errors.Is(err, subtitlePassWarmerBusy):
		return subtitlePassWaitWarmer
	case errors.Is(err, subtitlePassEngineBusy):
		return subtitlePassWaitEngine
	}
	return subtitlePassWaitNone
}

func (s *subtitlePassSchedule) wait(ctx context.Context, bytes int, wake bool, cooldown int, admit func() error) error {
	if bytes < 0 || bytes > subtitleLocalPieceBytes {
		return errSubtitlePassInvalid
	}
	now := time.Now()
	waitAt, notBefore := now, now
	if cooldown != subtitlePassWaitNone {
		notBefore = now.Add(subtitlePassRetryDelay)
	}
	current := subtitlePassWaitNone
	defer func() {
		if current != subtitlePassWaitNone {
			s.waitNS[current].Add(int64(time.Since(waitAt)))
			s.waiting.Store(subtitlePassWaitNone)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		now = time.Now()
		reason, delay, err := s.waitReason(now, bytes, wake, cooldown, notBefore, admit)
		if err != nil || reason == subtitlePassWaitNone {
			return err
		}
		if reason != current {
			if current != subtitlePassWaitNone {
				s.waitNS[current].Add(int64(now.Sub(waitAt)))
			}
			current, waitAt = reason, now
			s.waits[reason].Add(1)
			s.waiting.Store(uint32(reason))
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
		case <-s.changed:
		case <-t.C:
		}
		t.Stop()
	}
}

func (s *subtitlePassSchedule) waitReason(now time.Time, bytes int, wake bool, cooldown int, notBefore time.Time, admit func() error) (int, time.Duration, error) {
	if err := admit(); err != nil {
		if reason := subtitlePassWaitFor(err); reason != subtitlePassWaitNone {
			return reason, subtitlePassWaitPoll, nil
		}
		return 0, 0, err
	}
	speed := s.pieceLimit(now)
	if now.Before(notBefore) {
		return cooldown, notBefore.Sub(now), nil
	}
	if wake {
		if now.Before(s.nextWake) {
			return subtitlePassWaitWake, s.nextWake.Sub(now), nil
		}
		if s.liveSlot() < 0 {
			return subtitlePassWaitLive, subtitlePassWaitPoll, nil
		}
	}
	if missing := float64(bytes) - s.piece.TokensAt(now); missing > 0 {
		delay := time.Duration(math.Ceil(missing * float64(time.Second) / float64(speed)))
		if s.steady.Load() {
			// A viewer can finish without issuing another read to signal us.
			delay = min(delay, subtitlePassWaitPoll)
		}
		return subtitlePassWaitRate, delay, nil
	}
	return subtitlePassWaitNone, 0, nil
}

func (s *subtitlePassSchedule) permitPiece(bytes int64, wake bool) error {
	now := time.Now()
	s.pieceLimit(now)
	if wake {
		if now.Before(s.nextWake) || s.liveSlot() < 0 {
			return errSubtitlePassWaitWake
		}
	}
	if bytes <= 0 || bytes > subtitleLocalPieceBytes {
		return errSubtitlePassInvalid
	}
	if !s.piece.AllowN(now, int(bytes)) {
		return errSubtitlePassWaitRate
	}
	return nil
}

// Update the rate on the pass worker and keep the existing token debt.
func (s *subtitlePassSchedule) pieceLimit(now time.Time) rate.Limit {
	speed := rate.Limit(subtitlePassPieceRate)
	if s.steady.Load() {
		speed = subtitlePassViewingRate
	}
	if speed != s.piece.Limit() {
		s.piece.SetLimitAt(now, speed)
	}
	return speed
}

type subtitlePassActivation struct {
	hash   string
	closed <-chan struct{}
}

func (s *subtitlePassSchedule) activate(ctx context.Context, hash string, wake func(context.Context) (<-chan struct{}, error)) error {
	now := time.Now()
	slot := s.liveSlot()
	if now.Before(s.nextWake) || slot < 0 {
		return errSubtitlePassWaitWake
	}
	s.nextWake = now.Add(subtitlePassWakeSpacing)
	closed, err := wake(ctx)
	if closed != nil {
		s.live[slot] = subtitlePassActivation{hash: hash, closed: closed}
		s.activations.Add(1)
	}
	return err
}

func (s *subtitlePassSchedule) liveSlot() int {
	slot, active := -1, 0
	steady := s.steady.Load()
	for i, activation := range s.live {
		if activation.closed != nil {
			select {
			case <-activation.closed:
				s.live[i] = subtitlePassActivation{}
			default:
				// A confirmed viewer can take over one of our generations.
				// It still occupies a global slot and cannot be a work target.
				if steady && (s.viewerOwns == nil || !s.viewerOwns(activation.hash)) {
					active++
				}
			}
		}
		if slot < 0 && s.live[i].closed == nil {
			slot = i
		}
	}
	if steady && active > 0 {
		return -1
	}
	return slot
}
