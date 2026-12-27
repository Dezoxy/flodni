package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

// Both viewers share a single Core session. A snapshot describes the file's
// last read, which may even belong to the scanner. Never label it by viewer.
type sharedSummary struct {
	Phase string `json:"phase"`
	Opens int    `json:"opens"`
	Known int    `json:"known"`
	Empty int    `json:"empty"`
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
	const count = (4 << 20) / capacityChunk
	var sections []capacityReader
	for _, offset := range []int64{80 << 20, 112 << 20, 144 << 20, 192 << 20} {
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
		End           *int64 `json:"last_read_end"`
		Ahead         *int64 `json:"ahead_bytes"`
	}
	if !cutObject(body, &snapshot) || len(snapshot.Open) != 1 || !cutObject(snapshot.Open[0], &row) ||
		row.ID == 0 || row.Path != "/mnt/flodni-real/"+name || row.Outcome != "open" || row.Size != capacitySize ||
		row.End == nil || *row.End <= 0 || *row.End >= capacitySize {
		return errors.New("shared session unavailable")
	}
	if row.Ahead != nil {
		if *row.Ahead < 0 || *row.Ahead > capacitySize-*row.End {
			return errors.New("invalid shared coverage")
		}
		s.Known++
		if *row.Ahead == 0 {
			s.Empty++
		}
	}
	return nil
}

type sharedWindow struct {
	polls capacitySpan
	scan  capacitySpan
}

// Start only after both verified seek calls. A poll and a short pause
// separate unpaced bursts. Baseline issues the same polls without the scan.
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
	for i := range 4 {
		if i > 0 {
			select {
			case <-ctx.Done():
				return window, context.Cause(ctx)
			case <-time.After(250 * time.Millisecond):
			}
		}
		if i == 0 {
			window.polls.start = time.Now()
		}
		body := pollBody(ctx, client, "/api/sessions?outcome=open", 256<<10)
		window.polls.end = time.Now()
		if err := s.sample(body, name); err != nil {
			return window, err
		}
		if s.Phase == "scan" {
			r := &sections[i]
			if err := r.read(ctx, root, "", capacityPhases{strictClose: true}); err != nil {
				return window, fmt.Errorf("shared scan: %w", err)
			}
			if i == 0 {
				window.scan.start = r.reads[0].start
			}
			window.scan.end = r.reads[len(r.reads)-1].end
			s.Opens++
		}
	}
	if s.Known == 0 {
		return window, errors.New("shared coverage unavailable")
	}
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
	if window.polls.start.Before(start) || window.polls.end.After(end) || window.polls.end.Before(window.polls.start) {
		return result, errors.New("shared polls outside viewer window")
	}
	scan := window.scan
	scanning := !scan.start.IsZero()
	if scanning && (scan.start.Before(start) || scan.end.After(end)) {
		return result, errors.New("shared scan outside viewer window")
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
