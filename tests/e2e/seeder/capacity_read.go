package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	capacityMount    = "/mnt/flodni-virtual"
	capacityChunk    = 128 << 10
	capacityPrefix   = 48
	capacityReads    = capacityPrefix + 144
	capacityInterval = capacityChunk * 8 * time.Second / 25_000_000
)

type capacitySpan struct{ start, end time.Time }
type capacityViewer struct {
	ID         string  `json:"id"`
	Bytes      int     `json:"bytes"`
	FirstMS    float64 `json:"first_ms"`
	SeekMS     float64 `json:"seek_ms"`
	P95MS      float64 `json:"p95_ms"`
	P99MS      float64 `json:"p99_ms"`
	Mbps       float64 `json:"mbps"`
	Stalls     int     `json:"stalls"`
	MaxGapMS   float64 `json:"max_gap_ms"`
	DuringHold int     `json:"during_hold"`
}
type capacityReport struct {
	Case    string            `json:"case"`
	HoldMS  float64           `json:"hold_ms"`
	Viewers [4]capacityViewer `json:"viewers"`
}

// Prepare a digest per read before starting any viewer. Keeping all four
// expected byte streams resident would inflate the Core container by 96 MiB.
func capacityDigests(id int) [capacityReads][sha256.Size]byte {
	source := rand.NewChaCha8([32]byte{capacitySeed + byte(id)})
	buf := make([]byte, capacityChunk)
	var expected [capacityReads][sha256.Size]byte
	for i := range expected {
		if id == 3 && i == capacityPrefix {
			// ChaCha8 is an infinite stream. Skip from the prefix end to D's seek.
			_, _ = io.CopyN(io.Discard, source, capacitySeek-capacityPrefix*capacityChunk)
		}
		_, _ = source.Read(buf)
		expected[i] = sha256.Sum256(buf)
	}
	return expected
}

func verifyCapacityRead(buf []byte, n int, err error, want [sha256.Size]byte) error {
	switch {
	case err != nil:
		return errors.New("read error")
	case n != len(buf):
		return errors.New("short read")
	case sha256.Sum256(buf) != want:
		return errors.New("wrong bytes")
	}
	return nil
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func measureCapacity(id int, open time.Time, reads []capacitySpan, hold capacitySpan) capacityViewer {
	m := capacityViewer{ID: string(rune('A' + id)), Bytes: len(reads) * capacityChunk}
	var steady []time.Duration
	for i, r := range reads {
		delay := r.end.Sub(r.start)
		switch {
		case i == 0:
			delay = r.end.Sub(open)
			m.FirstMS = milliseconds(delay)
		case id == 3 && i == capacityPrefix:
			m.SeekMS = milliseconds(delay)
		default:
			steady = append(steady, delay)
		}
		if i > 0 {
			m.MaxGapMS = max(m.MaxGapMS, milliseconds(r.end.Sub(reads[i-1].end)))
		}
		if delay > 500*time.Millisecond {
			m.Stalls++
		}
		if !r.start.Before(hold.start) && !r.end.After(hold.end) {
			m.DuringHold++
		}
	}
	slices.Sort(steady)
	// Nearest rank over steady calls. Neither pacing nor the prefix barrier
	// enters these samples, but both contribute to elapsed delivery time.
	m.P95MS = milliseconds(steady[(95*len(steady)-1)/100])
	m.P99MS = milliseconds(steady[(99*len(steady)-1)/100])
	m.Mbps = float64(m.Bytes*8) / reads[len(reads)-1].end.Sub(open).Seconds() / 1e6
	return m
}

func checkCapacityHold(mode string, hold, seek capacitySpan, viewers [4]capacityViewer) error {
	if seek.start.After(hold.start) || !seek.end.After(hold.end) {
		return errors.New("viewer D: seek did not span source hold")
	}
	if mode == "outage" {
		if hold.end.Sub(hold.start) < 2*time.Second {
			return errors.New("source hold too short")
		}
		for id := range 3 {
			if viewers[id].DuringHold < 2 {
				return fmt.Errorf("viewer %c: insufficient reads during outage", 'A'+id)
			}
		}
	}
	return nil
}

// Use the same confined root for stat and open. A symlink cannot redirect a
// viewer outside the mount even if a component changes after validation.
func capacityPath(root *os.Root, path string, seen []os.FileInfo) (os.FileInfo, error) {
	name, err := filepath.Rel(root.Name(), path)
	if err != nil || !filepath.IsAbs(path) || filepath.Clean(path) != path || !filepath.IsLocal(name) {
		return nil, errors.New("invalid fixture path")
	}
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != capacitySize {
		return nil, errors.New("invalid fixture or size")
	}
	for _, other := range seen {
		if os.SameFile(info, other) {
			return nil, errors.New("duplicate fixture")
		}
	}
	return info, nil
}

func beginCapacitySeek(out string) error {
	for _, marker := range []string{"source.held", "source.resumed", "viewer.release", "viewer.seek"} {
		if _, err := os.Lstat(filepath.Join(out, marker)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("unexpected %s before seek", marker)
		}
	}
	if err := writeAtomic(filepath.Join(out, "viewer.seek"), "1"); err != nil {
		return errors.New("seek marker failed")
	}
	return nil
}

type capacityReader struct {
	name     string
	info     os.FileInfo
	expected [capacityReads][sha256.Size]byte
	open     time.Time
	reads    [capacityReads]capacitySpan
}

type capacityPhases struct {
	start, prefixDone, proceed, seeking, seekDone chan struct{}
}

func (r *capacityReader) read(ctx context.Context, id int, root *os.Root, out string, p capacityPhases) error {
	buf := make([]byte, capacityChunk)
	<-p.start
	r.open = time.Now()
	f, err := root.Open(r.name)
	if err != nil {
		return errors.New("open failed")
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err != nil || !os.SameFile(info, r.info) || info.Size() != capacitySize {
		return errors.New("fixture changed at open")
	}
	var next time.Time
	for i := range r.reads {
		if delay := time.Until(next); delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		if i == capacityPrefix {
			// Line up the measured window even when initial activation was slow.
			p.prefixDone <- struct{}{}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-p.proceed:
			}
		}
		off := int64(i * capacityChunk)
		if id == 3 && i >= capacityPrefix {
			off = capacitySeek + int64((i-capacityPrefix)*capacityChunk)
			if i == capacityPrefix {
				if err := beginCapacitySeek(out); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		call := &r.reads[i]
		call.start = time.Now()
		if id == 3 && i == capacityPrefix {
			close(p.seeking)
		}
		n, readErr := f.ReadAt(buf, off)
		call.end = time.Now()
		if id == 3 && i == capacityPrefix {
			close(p.seekDone)
		}
		if err := verifyCapacityRead(buf, n, readErr, r.expected[i]); err != nil {
			return fmt.Errorf("read %d: %w", i+1, err)
		}
		// Each call is paced from its own actual start, never from a backlog.
		next = call.start.Add(capacityInterval)
	}
	return nil
}

// Bound marker waits independently of the seeder. Stop immediately if a
// cache hit or an early response makes D's requested piece unnecessary.
func capacityHold(ctx context.Context, mode, out string, seekDone <-chan struct{}) (capacitySpan, error) {
	var hold capacitySpan
	early := errors.New("viewer D: seek completed before release")
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return hold, context.Cause(ctx)
		case <-seekDone:
			return hold, early
		case <-deadline.C:
			return hold, errors.New("viewer D: source hold timeout")
		case <-tick.C:
		}
		if _, err := os.Stat(filepath.Join(out, "source.held")); err == nil {
			break
		} else if !errors.Is(err, os.ErrNotExist) {
			return hold, errors.New("source hold check failed")
		}
	}
	hold.start = time.Now()
	if mode == "outage" {
		select {
		case <-ctx.Done():
			return hold, context.Cause(ctx)
		case <-seekDone:
			return hold, early
		case <-time.After(2 * time.Second):
		}
	}
	resumed := filepath.Join(out, "source.resumed")
	if _, err := os.Lstat(resumed); !errors.Is(err, os.ErrNotExist) {
		return hold, errors.New("viewer D: unexpected resume before release")
	}
	select {
	case <-seekDone:
		return hold, early
	default:
	}
	hold.end = time.Now()
	if err := writeAtomic(filepath.Join(out, "viewer.release"), "1"); err != nil {
		return hold, errors.New("release marker failed")
	}
	resumeCtx, cancel := context.WithTimeoutCause(ctx, 5*time.Second, errors.New("viewer D: source resume timeout"))
	defer cancel()
	if err := waitForFile(resumeCtx, resumed); err != nil {
		return hold, context.Cause(resumeCtx)
	}
	return hold, nil
}

func readCapacity(ctx context.Context, mode, out string) (capacityReport, error) {
	report := capacityReport{Case: mode}
	if err := waitForFile(ctx, filepath.Join(out, "source.ready")); err != nil {
		return report, errors.New("source ready timeout")
	}
	root, err := os.OpenRoot(capacityMount)
	if err != nil {
		return report, errors.New("virtual mount unavailable")
	}
	defer func() { _ = root.Close() }()
	var readers [4]capacityReader
	var seen []os.FileInfo
	for id := range readers {
		path, err := os.ReadFile(filepath.Join(out, fmt.Sprintf("%c.path", 'a'+id)))
		if err != nil {
			return report, fmt.Errorf("viewer %c: fixture path unavailable", 'A'+id)
		}
		full := strings.TrimSpace(string(path))
		info, err := capacityPath(root, full, seen)
		if err != nil {
			return report, fmt.Errorf("viewer %c: %w", 'A'+id, err)
		}
		seen = append(seen, info)
		readers[id] = capacityReader{name: strings.TrimPrefix(full, capacityMount+"/"), info: info, expected: capacityDigests(id)}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	phases := capacityPhases{
		start: make(chan struct{}), prefixDone: make(chan struct{}, 4), proceed: make(chan struct{}),
		seeking: make(chan struct{}), seekDone: make(chan struct{}),
	}
	var ready sync.WaitGroup
	ready.Add(len(readers))
	done := make(chan struct{}, 4)
	for id := range readers {
		go func() {
			ready.Done()
			if err := readers[id].read(ctx, id, root, out, phases); err != nil {
				cancel(fmt.Errorf("viewer %c: %w", 'A'+id, err))
				return
			}
			done <- struct{}{}
		}()
	}
	ready.Wait()
	close(phases.start)
	for range readers {
		select {
		case <-ctx.Done():
			return report, context.Cause(ctx)
		case <-phases.prefixDone:
		}
	}
	close(phases.proceed)
	select {
	case <-ctx.Done():
		return report, context.Cause(ctx)
	case <-phases.seeking:
	}
	hold, err := capacityHold(ctx, mode, out, phases.seekDone)
	if err != nil {
		return report, err
	}
	report.HoldMS = milliseconds(hold.end.Sub(hold.start))
	for range readers {
		select {
		case <-ctx.Done():
			return report, context.Cause(ctx)
		case <-done:
		}
	}
	for i := range readers {
		report.Viewers[i] = measureCapacity(i, readers[i].open, readers[i].reads[:], hold)
	}
	return report, checkCapacityHold(mode, hold, readers[3].reads[capacityPrefix], report.Viewers)
}

func runCapacityRead(out string) error {
	mode := os.Getenv("CAPACITY_CASE")
	if mode != "baseline" && mode != "outage" {
		return errors.New("invalid CAPACITY_CASE")
	}
	// The helper exits on timeout even if FUSE cannot interrupt an in-flight
	// open, stat, read or close. Only the caller writes the final JSON line.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var report capacityReport
	result := make(chan error, 1)
	go func() {
		var err error
		report, err = readCapacity(ctx, mode, out)
		result <- err
	}()
	select {
	case <-ctx.Done():
		return errors.New("capacity reader timeout")
	case err := <-result:
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}
}
