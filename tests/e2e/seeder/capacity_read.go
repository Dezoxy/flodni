package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	capacityMount  = "/mnt/flodni-virtual"
	capacityChunk  = 128 << 10
	capacityPrefix = 48
	capacityReads  = capacityPrefix + 144
	matrixReads    = 96
)

type capacitySpan struct{ start, end time.Time }
type capacityViewer struct {
	Shared     *sharedViewer `json:"shared,omitempty"`
	ID         string        `json:"id"`
	Bytes      int           `json:"bytes"`
	FirstMS    float64       `json:"first_ms"`
	SeekMS     float64       `json:"seek_ms"`
	P95MS      float64       `json:"p95_ms"`
	P99MS      float64       `json:"p99_ms"`
	Mbps       float64       `json:"mbps"`
	Stalls     int           `json:"stalls"`
	MaxGapMS   float64       `json:"max_gap_ms"`
	DuringHold int           `json:"during_hold"`
}
type capacityReport struct {
	Shared    *sharedSummary   `json:"shared,omitempty"`
	Case      string           `json:"case"`
	HoldMS    *float64         `json:"hold_ms,omitempty"`
	ColdMS    *float64         `json:"cold_ms,omitempty"`
	ReopenMS  *float64         `json:"reopen_ms,omitempty"`
	ScanBytes int              `json:"scan_bytes,omitempty"`
	Layout    string           `json:"layout,omitempty"`
	Mbps      int              `json:"mbps,omitempty"`
	Poll      *pollSummary     `json:"poll,omitempty"`
	Viewers   []capacityViewer `json:"viewers"`
}

// Prepare a digest per read before starting any viewer. Keeping the expected
// byte streams resident would inflate the Core container by up to 384 MiB.
func capacityDigests(id int, offset int64, count int, seek bool) [][sha256.Size]byte {
	source := rand.NewChaCha8([32]byte{capacitySeed + byte(id)})
	_, _ = io.CopyN(io.Discard, source, offset)
	buf := make([]byte, capacityChunk)
	expected := make([][sha256.Size]byte, count)
	for i := range expected {
		if seek && i == capacityPrefix {
			// ChaCha8 is an infinite stream. Skip from the prefix end to D's seek.
			_, _ = io.CopyN(io.Discard, source, capacitySeek-capacityPrefix*capacityChunk)
		}
		_, _ = source.Read(buf)
		expected[i] = sha256.Sum256(buf)
	}
	return expected
}

var errCapacityRead = errors.New("read error")

func verifyCapacityRead(buf []byte, n int, err error, want [sha256.Size]byte) error {
	// Only a zero-byte I/O failure can be reported as overload. ReadAt
	// returns EOF on truncation, including when no bytes were returned.
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("short read")
	case n == 0 && err != nil:
		return errCapacityRead
	case n != len(buf):
		return errors.New("short read")
	case err != nil:
		return errors.New("unexpected read status")
	case sha256.Sum256(buf) != want:
		return errors.New("wrong bytes")
	}
	return nil
}

func milliseconds(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

func (reader *capacityReader) measure(hold capacitySpan) capacityViewer {
	open, reads := reader.open, reader.reads
	m := capacityViewer{ID: reader.label, Bytes: len(reads) * capacityChunk}
	var steady []time.Duration
	for i, r := range reads {
		delay := r.end.Sub(r.start)
		switch {
		case i == 0:
			delay = r.end.Sub(open)
			m.FirstMS = milliseconds(delay)
		case (reader.seek || reader.jump != 0) && i == capacityPrefix:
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

func checkCapacityHold(mode string, minimum time.Duration, hold, seek capacitySpan, viewers []capacityViewer) error {
	if seek.start.After(hold.start) || !seek.end.After(hold.end) {
		return errors.New("viewer D: seek did not span source hold")
	}
	if interruptedCase(mode) {
		if hold.end.Sub(hold.start) < minimum {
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
func capacityPath(root *os.Root, path string, size int64, seen []os.FileInfo) (os.FileInfo, error) {
	name, err := filepath.Rel(root.Name(), path)
	if err != nil || !filepath.IsAbs(path) || filepath.Clean(path) != path || !filepath.IsLocal(name) {
		return nil, errors.New("invalid fixture path")
	}
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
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
	jump     int64
	label    string
	name     string
	info     os.FileInfo
	offset   int64
	interval time.Duration
	seek     bool
	tail     bool
	expected [][sha256.Size]byte
	open     time.Time
	reads    []capacitySpan
}

type capacityPhases struct {
	sought                                        chan struct{}
	strictClose                                   bool
	start, prefixDone, proceed, seeking, seekDone chan struct{}
	matrix                                        bool
	overload                                      bool
	cut                                           bool
}

func newCapacityPhases(mode string, viewers int) capacityPhases {
	p := capacityPhases{
		start: make(chan struct{}), prefixDone: make(chan struct{}, viewers),
		proceed: make(chan struct{}), matrix: mode == "matrix",
		overload: mode == "matrix" && viewers > 8, cut: mode == "mixed-cut",
	}
	if !p.matrix {
		p.seeking, p.seekDone = make(chan struct{}), make(chan struct{})
	}
	return p
}

func (p capacityPhases) waitForPeers(ctx context.Context) error {
	p.prefixDone <- struct{}{} // One signal per viewer, buffered for the full group.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.proceed:
		return nil
	}
}

func (r *capacityReader) read(ctx context.Context, root *os.Root, out string, p capacityPhases) (err error) {
	buf := make([]byte, capacityChunk)
	if p.start != nil {
		<-p.start
	}
	r.open = time.Now()
	f, err := root.Open(r.name)
	if err != nil {
		return errors.New("open failed")
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && (p.overload || p.strictClose) &&
			(err == nil || errors.Is(err, errCapacityRead) || errors.Is(err, context.Canceled)) {
			err = errors.New("close failed")
		}
	}()
	if info, err := f.Stat(); err != nil || !os.SameFile(info, r.info) || info.Size() != r.info.Size() {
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
		if !p.matrix && i == capacityPrefix {
			// Line up the measured window even when initial activation was slow.
			if err := p.waitForPeers(ctx); err != nil {
				return err
			}
		}
		off := r.readOffset(i)
		if r.jump != 0 && i >= capacityPrefix {
			off = r.jump + int64(i-capacityPrefix)*capacityChunk
		}
		if r.seek && i == capacityPrefix {
			if err := beginCapacitySeek(out); err != nil {
				return err
			}
			if p.cut {
				// The seeder must finish dropping D before the first tail call.
				if err := waitCapacityHeld(ctx, out, nil); err != nil {
					return err
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		call := &r.reads[i]
		call.start = time.Now()
		if r.seek && i == capacityPrefix {
			close(p.seeking)
		}
		n, readErr := f.ReadAt(buf, off)
		call.end = time.Now()
		if r.seek && i == capacityPrefix {
			close(p.seekDone)
		}
		if err := verifyCapacityRead(buf, n, readErr, r.expected[i]); err != nil {
			return fmt.Errorf("read %d: %w", i+1, err)
		}
		if p.sought != nil && i == capacityPrefix {
			p.sought <- struct{}{}
		}
		if r.tail && i == capacityPrefix {
			if err := writeAtomic(filepath.Join(out, "viewer.received"), "1"); err != nil {
				return errors.New("receipt marker failed")
			}
		}
		// Each call is paced from its own actual start, never from a backlog.
		next = call.start.Add(r.interval)
		if p.matrix && i == 0 {
			// Cold opens belong to first-byte latency. Wait outside all read
			// spans and let the barrier absorb any remaining pacing delay.
			if err := p.waitForPeers(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// Bound marker waits independently of the seeder. Stop immediately if a
// cache hit or an early response makes D's requested piece unnecessary.
func waitCapacityHeld(ctx context.Context, out string, seekDone <-chan struct{}) error {
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-seekDone:
			return errors.New("seek completed before release")
		case <-deadline.C:
			return errors.New("source hold timeout")
		case <-tick.C:
		}
		if _, err := os.Stat(filepath.Join(out, "source.held")); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return errors.New("source hold check failed")
		}
	}
}

func capacityHold(ctx context.Context, mode, out string, seekDone <-chan struct{}, duration time.Duration) (capacitySpan, error) {
	var hold capacitySpan
	early := errors.New("viewer D: seek completed before release")
	if mode != "mixed-cut" {
		if err := waitCapacityHeld(ctx, out, seekDone); err != nil {
			if ctx.Err() != nil {
				return hold, context.Cause(ctx)
			}
			return hold, fmt.Errorf("viewer D: %w", err)
		}
	}
	hold.start = time.Now()
	if interruptedCase(mode) {
		select {
		case <-ctx.Done():
			return hold, context.Cause(ctx)
		case <-seekDone:
			return hold, early
		case <-time.After(duration):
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

func capacityReaders(root *os.Root, out string, report capacityReport) ([]capacityReader, error) {
	count, mbps := capacityReads, 25
	if report.Case == "matrix" && report.Shared == nil {
		count, mbps = matrixReads, report.Mbps
	}
	readers := make([]capacityReader, len(report.Viewers))
	size := matrixFileSize(len(readers))
	stagger := int64(2 << 20)
	if len(readers) > 8 {
		stagger = 512 << 10
	}
	var seen []os.FileInfo
	for id := range readers {
		r := &readers[id]
		r.label = matrixLabel(id, len(readers))
		fixture := id
		if report.Layout == "shared" && id > 0 {
			// Pin every open to the first viewer's original identity.
			fixture = 0
			r.name, r.info = readers[0].name, readers[0].info
			r.offset = int64(id) * stagger
		} else {
			path, err := os.ReadFile(filepath.Join(out, strings.ToLower(r.label)+".path"))
			if err != nil {
				return nil, fmt.Errorf("viewer %s: fixture path unavailable", r.label)
			}
			full := strings.TrimSpace(string(path))
			info, err := capacityPath(root, full, size, seen)
			if err != nil {
				return nil, fmt.Errorf("viewer %s: %w", r.label, err)
			}
			seen = append(seen, info)
			r.name, r.info = strings.TrimPrefix(full, root.Name()+"/"), info
		}
		r.seek = report.Case != "matrix" && id == 3
		r.interval = capacityChunk * 8 * time.Second / time.Duration(mbps*1e6)
		if mixedCase(report.Case) && id == 1 {
			r.offset = 80 << 20
		}
		r.tail = r.seek && mixedCase(report.Case)
		if report.Shared != nil {
			r.jump = [2]int64{160 << 20, 48 << 20}[id]
			r.expected = append(capacityDigests(0, r.offset, capacityPrefix, false), capacityDigests(0, r.jump, count-capacityPrefix, false)...)
		} else if r.tail {
			r.expected = mixedSeekDigests()
		} else {
			r.expected = capacityDigests(fixture, r.offset, count, r.seek)
		}
		r.reads = make([]capacitySpan, count)
	}
	return readers, nil
}

// Cancel peers on the first failure, including before the first-read barrier.
// A recoverable read error is safe to report only after every in-flight call
// and close has returned. Keep the original deadline while draining results.
func waitOverload(parent context.Context, cancel context.CancelCauseFunc, p capacityPhases, done <-chan error, viewers int) error {
	var failure error
	arrived := 0
	for remaining := viewers; remaining > 0; {
		select {
		case <-parent.Done():
			return errors.New("capacity reader timeout")
		case <-p.prefixDone:
			arrived++
			if arrived == viewers {
				close(p.proceed)
			}
		case err := <-done:
			remaining--
			if err == nil || (failure != nil && errors.Is(err, context.Canceled)) {
				continue
			}
			if failure == nil {
				cancel(err)
				failure = err
			} else if errors.Is(failure, errCapacityRead) && !errors.Is(err, errCapacityRead) {
				failure = err
			}
		}
	}
	if parent.Err() != nil {
		return errors.New("capacity reader timeout")
	}
	return failure
}

func readCapacity(ctx context.Context, mode, out, mount string) (capacityReport, error) {
	return readCapacityWithPoll(ctx, mode, out, mount, nil)
}

func readCapacityWithPoll(ctx context.Context, mode, out, mount string, client *http.Client) (capacityReport, error) {
	report := capacityReport{Case: mode}
	cut, err := cutConfig(mode)
	if err != nil {
		return report, err
	}
	viewers := 4
	if mode == "matrix" {
		viewers, report.Layout, report.Mbps, err = matrixConfig()
		if err != nil {
			return report, err
		}
	}
	flag, poll := os.LookupEnv("CAPACITY_POLL")
	if poll && (flag != "1" || mode != "matrix" || viewers != 4 || report.Layout != "separate" || report.Mbps != 25) {
		return report, errors.New("invalid CAPACITY_POLL")
	}
	if phase, set := os.LookupEnv("CAPACITY_SHARED_SEEK"); set {
		if (phase != "baseline" && phase != "scan") || mode != "matrix" || viewers != 2 || report.Layout != "shared" || report.Mbps != 25 {
			return report, errors.New("invalid CAPACITY_SHARED_SEEK")
		}
		report.Shared = &sharedSummary{Phase: phase}
	}
	report.Viewers = make([]capacityViewer, viewers)
	if err := waitForFile(ctx, filepath.Join(out, "source.ready")); err != nil {
		return report, errors.New("source ready timeout")
	}
	root, err := os.OpenRoot(mount)
	if err != nil {
		return report, errors.New("virtual mount unavailable")
	}
	defer func() { _ = root.Close() }()
	readers, err := capacityReaders(root, out, report)
	if err != nil {
		return report, err
	}
	var scanDone chan capacitySpan
	if mixedCase(mode) {
		if err := report.mixedStarts(ctx, root, &readers[0]); err != nil {
			return report, err
		}
		scanDone = make(chan capacitySpan, 1)
	}
	parent := ctx
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	phases := newCapacityPhases(mode, viewers)
	var sections []capacityReader
	if report.Shared != nil {
		phases.strictClose = true
		phases.sought = make(chan struct{}, 2)
		if report.Shared.Phase == "scan" {
			sections = sharedSections(&readers[0])
		}
	}
	var ready sync.WaitGroup
	ready.Add(len(readers))
	done := make(chan error, viewers)
	for id := range readers {
		go func() {
			ready.Done()
			err := readers[id].read(ctx, root, out, phases)
			if err != nil {
				err = fmt.Errorf("viewer %s: %w", readers[id].label, err)
				if !phases.overload {
					cancel(err)
					return
				}
			}
			done <- err
		}()
	}
	ready.Wait()
	close(phases.start)
	if phases.overload {
		if err := waitOverload(parent, cancel, phases, done, viewers); err != nil {
			return report, err
		}
	} else {
		for range readers {
			select {
			case <-ctx.Done():
				return report, context.Cause(ctx)
			case <-phases.prefixDone:
			}
		}
		if cut.playback != "" {
			if err := cut.prepare(ctx, client, out, readers[3].name); err != nil {
				return report, err // deferred cancellation releases the prefix barrier
			}
		}
		close(phases.proceed)
	}
	var sharedTiming sharedWindow
	if report.Shared != nil {
		sharedTiming, err = report.Shared.observe(ctx, root, client, readers[0].name, phases.sought, sections)
		if ctx.Err() != nil {
			return report, context.Cause(ctx)
		}
		if err != nil {
			return report, err
		}
	}
	var evidence pollEvidence
	if poll {
		if client == nil {
			client = newPollClient()
		}
		evidence, err = pollCore(ctx, client)
		if ctx.Err() != nil {
			return report, context.Cause(ctx)
		}
		if err != nil {
			return report, err
		}
	}
	var hold capacitySpan
	if !phases.matrix {
		select {
		case <-ctx.Done():
			return report, context.Cause(ctx)
		case <-phases.seeking:
		}
		if scanDone != nil {
			go func() {
				scan, err := readers[0].readPrefix(ctx, root, mixedScanReads)
				if err != nil {
					cancel(fmt.Errorf("background scan: %w", err))
					return
				}
				scanDone <- scan
			}()
		}
		hold, err = capacityHold(ctx, mode, out, phases.seekDone, cut.hold)
		if err != nil {
			return report, err
		}
		report.HoldMS = new(milliseconds(hold.end.Sub(hold.start)))
	}
	if !phases.overload {
		for range readers {
			select {
			case <-ctx.Done():
				return report, context.Cause(ctx)
			case err := <-done:
				if err != nil {
					return report, err
				}
			}
		}
	}
	for i := range readers {
		report.Viewers[i] = readers[i].measure(hold)
	}
	if phases.matrix {
		if err := checkMatrixOverlap(readers); err != nil {
			return report, err
		}
		if report.Shared != nil {
			proof, err := sharedEvidence(readers, sharedTiming)
			if err != nil {
				return report, err
			}
			for i := range readers {
				report.Viewers[i].Shared = &proof[i]
			}
			for _, section := range sections {
				report.ScanBytes += len(section.reads) * capacityChunk
			}
		}
		if poll {
			report.Poll, err = evidence.report(readers)
		}
		return report, err
	}
	if scanDone != nil {
		select {
		case <-ctx.Done():
			return report, context.Cause(ctx)
		case scan := <-scanDone:
			if err := report.recordScan(scan, readers); err != nil {
				return report, err
			}
		}
	}
	return report, checkCapacityHold(mode, cut.hold, hold, readers[3].reads[capacityPrefix], report.Viewers)
}

func runCapacityRead(out string) error {
	mode := os.Getenv("CAPACITY_CASE")
	if mode != "baseline" && mode != "outage" && mode != "matrix" && !mixedCase(mode) {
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
		report, err = readCapacity(ctx, mode, out, capacityMount)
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
