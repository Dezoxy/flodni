package daemon

import (
	"sync"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/gostorm/torr/storage/torrstor"
	"flodni/internal/warmup"
)

const (
	engineSampleInterval = 15 * time.Second
	engineMinuteLimit    = 60
	maxEngineInteger     = 1<<53 - 1
)

// Only the sampler builds these fixed sets of numbers. No source labels,
// session records, identifiers or links are retained in a snapshot.
type dashboardEngineHealth struct {
	AgeMS         int64            `json:"age_ms"`
	Memory        map[string]int64 `json:"memory"`
	Fetch         map[string]int64 `json:"fetch"`
	DataSlot      map[string]int64 `json:"data_slot"`
	WakeLifecycle map[string]int64 `json:"wake_lifecycle"`
	History       [][7]*int64      `json:"history"`
}

func engineWaits(w torr.WaitStats) map[string]int64 {
	// Combine the fractional milliseconds without overflowing the sum
	// of three independently accumulated nanosecond counters.
	var ms, remainder int64
	for _, ns := range w.Nanos {
		if ns < 0 {
			return nil
		}
		ms += ns / int64(time.Millisecond)
		remainder += ns % int64(time.Millisecond)
	}
	return map[string]int64{
		"waiters": w.Waiters, "acquired_total": w.Counts[0], "cancelled_total": w.Counts[1],
		"timeout_total": w.Counts[2], "wait_ms_total": ms + remainder/int64(time.Millisecond),
	}
}

// Sample the cache walks away from HTTP, traffic sampling and publication.
func readEngineHealth() *dashboardEngineHealth {
	ra := raCache.MemoryStats()
	pieces := torrstor.CacheMemory()
	return &dashboardEngineHealth{
		Memory: map[string]int64{
			"readahead_payload_bytes":       ra.PayloadBytes,
			"readahead_active_bytes":        ra.ActiveBytes,
			"readahead_buffer_bytes":        ra.BufferBytes,
			"readahead_pool_bytes":          ra.PoolBytes,
			"readahead_copy_bytes":          ra.CopyBytes,
			"readahead_budget_bytes":        gc().ReadAheadBudget,
			"piece_complete_bytes":          pieces.CompleteBytes,
			"piece_partial_bytes":           pieces.PartialBytes,
			"piece_complete_capacity_bytes": pieces.CompleteCapacity,
			"piece_partial_capacity_bytes":  pieces.PartialCapacity,
			"piece_free_bytes":              pieces.FreeBytes,
			"piece_stranded_bytes":          pieces.StrandedBytes,
			"piece_budget_bytes":            piecePressure.budget.Load(),
			"piece_pressure":                int64(boolToInt(piecePressure.active.Load())),
			"piece_trimmed_bytes_total":     piecePressure.trimmed.Load(),
			"warmup_write_bytes":            warmup.WriteBufferBytes(),
			"demand_loan_bytes":             fetchMetrics.buffers[loanDemand].Load(),
			"pump_loan_bytes":               fetchMetrics.buffers[loanPump].Load(),
			"prefetch_loan_bytes":           fetchMetrics.buffers[loanPrefetch].Load(),
		},
		Fetch: map[string]int64{
			"ahead_in_flight":    fetchMetrics.inFlight[demandAhead].Load(),
			"direct_in_flight":   fetchMetrics.inFlight[demandDirect].Load(),
			"subtitle_in_flight": fetchMetrics.inFlight[demandSubtitle].Load(),
			"initial_total":      fetchMetrics.initial.Load(),
			"retry_total":        fetchMetrics.retries.Load(),
		},
		DataSlot:      engineWaits(dataSlotWaits.Snapshot()),
		WakeLifecycle: engineWaits(torr.LifecycleWaitStats()),
	}
}

type engineReaders struct{ active, ahead, gaps *int64 }

// Leave the read range unset so the shared active-reader check takes the
// pump cursor first, then measures just the eligible live FUSE deliveries.
// Never report the minimum of a partial census.
func readEngineReaders(now time.Time) engineReaders {
	var views []sessionView
	complete := true
	sessions.Range(func(_, value any) bool {
		if len(views) == dashboardSessionLimit {
			complete = false
			return false
		}
		s := value.(*TTFFSession)
		v := sessionView{sessionRecord: sessionRecord{Path: s.path, Hash: s.hash, Size: s.size, ID: s.id, Confirmed: s.confirmed.Load()}}
		v.SessionAgeSeconds = new(int64(now.Sub(time.Unix(0, s.openedAt.Load())) / time.Second))
		if ps := pumpStateFor(s.path); ps != nil {
			v.PumpOffset = new(ps.pumpOff.Load())
		}
		views = append(views, v)
		return true
	})
	if !complete || !markActiveBufferReadersWithin(now, views, 2*dashboardSessionLimit) {
		return engineReaders{}
	}
	var active int64
	for _, v := range views {
		if v.activeReader {
			active++
		} else if v.LastReadEnd != nil {
			// This reader qualified, but an unavailable piece map could
			// hide a smaller buffer or another gap.
			return engineReaders{}
		}
	}
	out := engineReaders{active: &active, gaps: new(pumpGapCount(views))}
	if ahead, ok := minAheadBytes(views); ok {
		out.ahead = &ahead
	}
	return out
}

type engineMinute struct {
	at time.Time
	engineReaders
	attempts, published int64
}

var processEngineHealth = new(engineHealthSampler)

type engineHealthSampler struct {
	mu      sync.Mutex
	at      time.Time
	current *dashboardEngineHealth
	minutes []engineMinute
}

func (s *engineHealthSampler) observe(now time.Time, current *dashboardEngineHealth, minute *engineMinute) {
	for _, gauges := range []map[string]int64{current.Memory, current.Fetch, current.DataSlot, current.WakeLifecycle} {
		if gauges == nil {
			current = nil
			break
		}
		for _, n := range gauges {
			if n < 0 || n > maxEngineInteger {
				current = nil
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.at.IsZero() && !now.After(s.at) {
		return
	}
	s.at, s.current = now, current
	if minute == nil {
		return
	}
	minute.at = now
	if len(s.minutes) == engineMinuteLimit {
		copy(s.minutes, s.minutes[1:])
		s.minutes = s.minutes[:engineMinuteLimit-1]
	}
	s.minutes = append(s.minutes, *minute)
}

func (s *engineHealthSampler) snapshot(now time.Time) *dashboardEngineHealth {
	s.mu.Lock()
	defer s.mu.Unlock()
	age := now.Sub(s.at)
	if s.current == nil || age < 0 || age > 3*engineSampleInterval {
		return nil
	}
	out := *s.current
	out.AgeMS = age.Milliseconds()
	out.History = make([][7]*int64, 0, len(s.minutes))
	var prev engineMinute
	for _, p := range s.minutes {
		age := now.Sub(p.at)
		if age >= time.Hour {
			continue
		}
		row := [7]*int64{new(age.Milliseconds()), nil, p.active, p.ahead, p.gaps, nil, nil}
		// A gap or reset starts a new baseline. A publication may finish
		// in the minute following its attempt.
		dt := p.at.Sub(prev.at)
		attempts, published := p.attempts-prev.attempts, p.published-prev.published
		if !prev.at.IsZero() && dt >= time.Millisecond && dt <= 90*time.Second &&
			attempts >= 0 && attempts <= maxEngineInteger && published >= 0 && published <= maxEngineInteger {
			row[1], row[5], row[6] = new(dt.Milliseconds()), &attempts, &published
		}
		out.History = append(out.History, row)
		prev = p
	}
	return &out
}

func (s *engineHealthSampler) run(stop <-chan struct{}) {
	ticker := time.NewTicker(engineSampleInterval)
	defer ticker.Stop()
	var lastMinute time.Time
	for {
		now := time.Now()
		var minute *engineMinute
		// Allow ordinary jitter on the fourth tick. A late sampler never
		// synthesizes missing intervals or dates an observation in the past.
		if now.Sub(lastMinute) >= time.Minute-engineSampleInterval/2 {
			lastMinute = now
			minute = &engineMinute{
				attempts: pumpRepairAttempts.Load(), published: pumpRepairPublications.Load(),
				engineReaders: readEngineReaders(now),
			}
		}
		s.observe(now, readEngineHealth(), minute)
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}
