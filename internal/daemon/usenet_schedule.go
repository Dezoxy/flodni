package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"flodni/internal/apiauth"
)

var nzbReleaseID = regexp.MustCompile(`^[0-9a-f]{64}$`)
var snapshotTime = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)

// A lease is a complete caller snapshot. Never derive links from the
// catalog or persist the lease. Only scheduled attempts consume cooldown.
type checkSchedule struct {
	gate    *sync.Mutex // shared with manual rechecks
	now     func() time.Time
	known   func(string) bool
	busy    func() bool
	check   func(context.Context, string) error
	missing error

	cancelWorker context.CancelFunc
	workerDone   chan struct{}

	mu             sync.Mutex
	ledger         checkLedger
	last, observed time.Time
	ids            []string
	backoff        time.Duration
	active         string
	cancel         context.CancelFunc

	ready                                  atomic.Bool
	available, absent, failed, interrupted atomic.Int64
}

func (s *checkSchedule) open(dir string) {
	now := s.now()
	s.observed = now // a pre-restart list cannot be replayed
	if !s.validClock(now) || !s.ledger.open(dir, now) {
		s.ledger.close()
		return
	}
	s.ready.Store(true)
}

func (s *checkSchedule) startWorker() {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelWorker = cancel
	s.workerDone = make(chan struct{})
	go func() {
		defer close(s.workerDone)
		s.run(ctx)
	}()
}

// Signal immediately, without waiting for the worker or a filesystem call.
func (s *checkSchedule) shutdown() {
	if s != nil {
		s.ready.Store(false)
		if s.cancelWorker != nil {
			s.cancelWorker()
		}
	}
}

// Join before closing the ledger or the provider.
func (s *checkSchedule) close() {
	if s == nil {
		return
	}
	s.shutdown()
	if s.workerDone != nil {
		<-s.workerDone
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ledger.close()
}

func (s *checkSchedule) validClock(now time.Time) bool {
	if now.Year() < 2000 || now.Year() >= 2100 || now.UTC().Before(s.last) {
		s.ready.Store(false)
		return false
	}
	s.last = now.UTC()
	return true
}

func (s *checkSchedule) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s == nil {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		w.WriteHeader(405)
		return
	}
	if id, ok := apiauth.IdentityFrom(r.Context()); !ok || !id.Scopes.Has(apiauth.ScopeLibrary) {
		w.WriteHeader(403)
		return
	}
	at, ids := decodeSchedule(http.MaxBytesReader(w, r.Body, 20<<10))
	if r.Context().Err() != nil || at.IsZero() || r.URL.RawQuery != "" {
		w.WriteHeader(400)
		return
	}
	w.WriteHeader(s.replace(at, ids))
}

func decodeSchedule(body io.Reader) (time.Time, []string) {
	var observed string
	var ids []string
	fields := map[string]any{"observed_at": &observed, "ids": &ids}
	dec := json.NewDecoder(body)
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return time.Time{}, nil
	}
	for dec.More() {
		tok, err := dec.Token()
		key, ok := tok.(string)
		if err != nil || !ok || fields[key] == nil || dec.Decode(fields[key]) != nil {
			return time.Time{}, nil
		}
		delete(fields, key)
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') || len(fields) != 0 || ids == nil {
		return time.Time{}, nil
	}
	if _, err := dec.Token(); err != io.EOF {
		return time.Time{}, nil
	}
	at, err := time.Parse(time.RFC3339Nano, observed)
	if err != nil || !snapshotTime.MatchString(observed) {
		return time.Time{}, nil
	}
	return at, ids
}

func (s *checkSchedule) replace(at time.Time, ids []string) int {
	if len(ids) > 256 {
		return 400
	}
	slices.Sort(ids)
	for i, id := range ids {
		if !nzbReleaseID.MatchString(id) || i > 0 && id == ids[i-1] {
			return 400
		}
		if !s.known(id) {
			return 404
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.ready.Load() || !s.validClock(now) || !s.ledger.current() {
		s.ready.Store(false)
		if s.cancel != nil {
			s.cancel()
		}
		return 503
	}
	if !at.After(s.observed) || at.After(now) || now.Sub(at) > 5*time.Minute {
		return 409
	}
	s.ids, s.observed = ids, at
	if s.cancel != nil && !slices.Contains(ids, s.active) {
		s.cancel()
	}
	return 204
}

func (s *checkSchedule) run(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx)
		}
	}
}

// The single worker reserves before any provider contact. A crash or
// cancellation may cost an opportunity, but cannot refund an attempt.
func (s *checkSchedule) begin(parent context.Context) (context.Context, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if !s.ready.Load() || !s.validClock(now) || len(s.ids) == 0 || parent.Err() != nil {
		return nil, ""
	}
	until := s.observed.Add(24 * time.Hour)
	if !now.Before(until) || now.UnixNano()-s.ledger.latest < int64(max(time.Hour, s.backoff)) {
		return nil, ""
	}
	id := s.ids[0]
	for _, candidate := range s.ids[1:] {
		if s.ledger.attempts[candidate] < s.ledger.attempts[id] {
			id = candidate
		}
	}
	if now.UnixNano()-s.ledger.attempts[id] < int64(6*time.Hour) || !s.known(id) || s.busy() {
		return nil, ""
	}
	now = s.now()
	if !s.validClock(now) || !now.Before(until) || parent.Err() != nil {
		return nil, ""
	}
	if !s.ledger.reserve(id, now.UnixNano()) {
		s.ready.Store(false)
		return nil, ""
	}
	// A catalog lookup can wait behind a manifest sync. Sample the budget
	// only after the last potentially blocking admission checks.
	eligible := parent.Err() == nil && s.known(id) && !s.busy()
	now = s.now()
	if !eligible || !s.ready.Load() || !s.validClock(now) || !now.Before(until) || parent.Err() != nil {
		s.interrupted.Add(1)
		return nil, ""
	}
	// Exhausting a short remaining lease is withdrawal, not provider failure.
	budget, cause := 120*time.Second, context.DeadlineExceeded
	if ttl := until.Sub(now); ttl <= budget {
		budget, cause = ttl, context.Canceled
	}
	ctx, cancel := context.WithTimeoutCause(parent, budget, cause)
	s.active, s.cancel = id, cancel
	return ctx, id
}

func (s *checkSchedule) tick(parent context.Context) {
	if !s.gate.TryLock() {
		return
	}
	defer s.gate.Unlock()
	ctx, id := s.begin(parent)
	if ctx == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.mu.Lock()
				now := s.now()
				if !s.ready.Load() || !s.validClock(now) || !now.Before(s.observed.Add(24*time.Hour)) || s.busy() {
					s.cancel()
				}
				s.mu.Unlock()
			}
		}
	}()
	err := s.check(ctx, id)
	cause := context.Cause(ctx)
	s.cancel()
	<-done
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active, s.cancel = "", nil
	switch {
	case errors.Is(cause, context.Canceled), parent.Err() != nil:
		s.interrupted.Add(1)
	case cause == nil && err == nil:
		s.available.Add(1)
		s.backoff = 0
	case cause == nil && errors.Is(err, s.missing):
		s.absent.Add(1)
		s.backoff = 0
	default:
		s.failed.Add(1)
		s.backoff = min(6*time.Hour, max(time.Hour, s.backoff)*2)
	}
}
