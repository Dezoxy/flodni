package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	sharedA       = 160 << 20
	sharedB       = 48 << 20
	sharedLength  = (capacityReads - capacityPrefix) * capacityChunk
	sectionLength = 4 << 20
)

func sectionOffsets() [4]int64 { return [4]int64{80 << 20, 112 << 20, 144 << 20, 192 << 20} }

type sharedCoverage struct {
	Samples int `json:"samples"`
	Known   int `json:"known"`
	Empty   int `json:"empty"`
}

type sharedSummary struct {
	Phase   string `json:"phase"`
	Opens   int    `json:"opens"`
	Known   int    `json:"known"`
	Empty   int    `json:"empty"`
	Regions struct {
		A, B    sharedCoverage
		Scanner sharedCoverage `json:"scanner"`
		Other   sharedCoverage `json:"other"`
	} `json:"regions"`
}

// These disjoint ranges describe fixture positions, never handle identities.
// FUSE reads crossing a boundary belong only to the file-wide observations.
func (s *sharedSummary) region(off, end int64) *sharedCoverage {
	switch {
	case off >= sharedA && end <= sharedA+sharedLength:
		return &s.Regions.A
	case off >= sharedB && end <= sharedB+sharedLength:
		return &s.Regions.B
	case s.Phase == "scan":
		for _, start := range sectionOffsets() {
			if off >= start && end <= start+sectionLength {
				return &s.Regions.Scanner
			}
		}
	}
	return &s.Regions.Other
}

type sharedViewer struct {
	SeekMiB         int     `json:"seek_mib"`
	ObservedSeconds float64 `json:"observed_seconds"`
	LongestMS       float64 `json:"longest_ms"`
	SlowReads       int     `json:"slow_reads"`
	DeadlineMisses  int     `json:"deadline_misses"`
	Overlap         int     `json:"post_seek_overlap"`
	DuringScan      int     `json:"during_scan"`
}

// Prepare the digest lists before either timed handle starts. Each section
// gets its own unpaced read loop and fresh root.Open on A's pinned file.
func sharedSections(r *capacityReader) []capacityReader {
	const count = sectionLength / capacityChunk
	var sections []capacityReader
	for _, offset := range sectionOffsets() {
		sections = append(sections, capacityReader{
			name: r.name, info: r.info, offset: offset, reads: make([]capacitySpan, count),
			expected: capacityDigests(0, offset, count, false),
		})
	}
	return sections
}

func (s *sharedSummary) sample(body []byte, name string) error {
	var snapshot struct{ Open []json.RawMessage }
	var row struct {
		ID            uint64
		Path, Outcome string
		Size          int64
		Offset        *int64 `json:"last_read_offset"`
		End           *int64 `json:"last_read_end"`
		Ahead         *int64 `json:"ahead_bytes"`
	}
	if !cutObject(body, &snapshot) || len(snapshot.Open) != 1 || !cutObject(snapshot.Open[0], &row) ||
		row.ID == 0 || row.Path != "/mnt/flodni-real/"+name || row.Outcome != "open" || row.Size != capacitySize ||
		row.Offset == nil || *row.Offset < 0 || row.End == nil || *row.End <= *row.Offset || *row.End >= capacitySize {
		return errors.New("shared session unavailable")
	}
	if row.Ahead != nil && (*row.Ahead < 0 || *row.Ahead > capacitySize-*row.End) {
		return errors.New("invalid shared coverage")
	}
	r := s.region(*row.Offset, *row.End)
	r.Samples++
	if row.Ahead != nil {
		s.Known++
		r.Known++
		if *row.Ahead == 0 {
			s.Empty++
			r.Empty++
		}
	}
	return nil
}

type sharedPolls [48]capacitySpan

type sharedWindow struct {
	polls sharedPolls
	scan  capacitySpan
}

// Pace from each actual request start. A slow response never produces a
// catch-up burst, and the scanner cannot extend the delay between polls.
func (s *sharedSummary) poll(ctx context.Context, client *http.Client, name string, polls *sharedPolls) error {
	var next time.Time
	for i := range polls {
		if delay := time.Until(next); delay > 0 {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(delay):
			}
		}
		span := &polls[i]
		span.start = time.Now()
		next = span.start.Add(67 * time.Millisecond)
		body := pollBody(ctx, client, "/api/sessions?outcome=open", 256<<10)
		span.end = time.Now()
		if err := s.sample(body, name); err != nil {
			return err
		}
	}
	if s.Regions.A.Known == 0 || s.Regions.B.Known == 0 {
		return errors.New("shared coverage unavailable")
	}
	return nil
}

// Start only after both verified seek calls. The scanner owns its sections
// and timing until the join. Only the polling loop records session samples.
func (s *sharedSummary) observe(ctx context.Context, root *os.Root, client *http.Client, name string, sought <-chan struct{}, sections []capacityReader) (sharedWindow, error) {
	var window sharedWindow
	for range 2 {
		select {
		case <-ctx.Done():
			return window, context.Cause(ctx)
		case <-sought:
		}
	}
	if client == nil {
		client = newPollClient()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var scan sync.WaitGroup
	if s.Phase == "scan" {
		scan.Go(func() {
			for i := range sections {
				if i > 0 {
					select {
					case <-ctx.Done():
						return
					case <-time.After(250 * time.Millisecond):
					}
				}
				r := &sections[i]
				if err := r.read(ctx, root, "", capacityPhases{strictClose: true}); err != nil {
					cancel(fmt.Errorf("shared scan: %w", err))
					return
				}
				if i == 0 {
					window.scan.start = r.reads[0].start
				}
				window.scan.end = r.reads[len(r.reads)-1].end
			}
		})
	}
	if err := s.poll(ctx, client, name, &window.polls); err != nil {
		cancel(err)
	}
	scan.Wait()
	if err := context.Cause(ctx); err != nil {
		return window, err
	}
	s.Opens = len(sections)
	return window, nil
}

func sharedEvidence(readers []capacityReader, window sharedWindow) ([2]sharedViewer, error) {
	var result [2]sharedViewer
	start, end := readers[0].reads[capacityPrefix].end, readers[0].reads[capacityReads-1].end
	if other := readers[1].reads[capacityPrefix].end; other.After(start) {
		start = other
	}
	if other := readers[1].reads[capacityReads-1].end; other.Before(end) {
		end = other
	}
	scan := window.scan
	scanning := !scan.start.IsZero()
	if scanning && (scan.start.Before(start) || scan.end.After(end)) {
		return result, errors.New("shared scan outside viewer window")
	}
	duringScan := false
	for _, poll := range window.polls {
		if poll.start.Before(start) || poll.end.After(end) || poll.end.Before(poll.start) {
			return result, errors.New("shared polls outside viewer window")
		}
		if scanning && !poll.start.Before(scan.start) && !poll.end.After(scan.end) {
			duringScan = true
		}
	}
	if scanning && !duringScan {
		return result, errors.New("no complete poll during shared scan")
	}
	for id, r := range readers {
		v := &result[id]
		v.SeekMiB = int(r.jump >> 20)
		v.ObservedSeconds = r.reads[capacityReads-1].end.Sub(r.open).Seconds()
		for i, call := range r.reads {
			delay := call.end.Sub(call.start)
			if i == 0 {
				delay = call.end.Sub(r.open)
			}
			v.LongestMS = max(v.LongestMS, milliseconds(delay))
			if delay > 100*time.Millisecond {
				v.SlowReads++
			}
			if i != 0 && i != capacityPrefix && delay > r.interval {
				v.DeadlineMisses++
			}
			if i > capacityPrefix && !call.start.Before(start) && !call.end.After(end) {
				v.Overlap++
				if scanning && !call.start.Before(scan.start) && !call.end.After(scan.end) {
					v.DuringScan++
				}
			}
		}
		if v.Overlap < 2 || scanning && v.DuringScan < 2 {
			return result, errors.New("insufficient shared progress")
		}
	}
	return result, nil
}
