package usenet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"time"
)

const (
	windowHead = iota
	windowTail
)

const (
	// MaxWindowBytes is the largest logical range retained at either end.
	MaxWindowBytes = MaxArticleBytes
	// WindowTailExtra covers a CBC predecessor and alignment at both ends.
	WindowTailExtra    = 2 * (archiveBlockMask + 1)
	windowCaptureLimit = 32 << 20
	windowSaveTimeout  = 250 * time.Millisecond
	windowLoadTimeout  = 100 * time.Millisecond
	windowKeyDomain    = "flodni/usenet/packed-window/v1\x00"
)

// WindowStore holds optional packed media ranges keyed by canonical manifest,
// file, and side. Load validates the stored record and returns immutable bytes.
// Calls must honor cancellation. The daemon owns the store's lifetime.
type WindowStore interface {
	Load(ctx context.Context, key [32]byte) (offset int64, data []byte, ok bool)
	Save(ctx context.Context, key [32]byte, offset int64, data []byte) bool
}

// SetWindowStore attaches an optional cache before the library is shared.
// A nil store retains the normal in-memory provider cache and read path.
func (l *Library) SetWindowStore(store WindowStore) {
	if l != nil {
		l.windowStore = store
		if store != nil {
			l.windowSaves = make(chan struct{}, 4)
		}
	}
}

func setWindowKeys(files []*File, manifestDigest [32]byte) {
	var input [len(windowKeyDomain) + sha256.Size + 4 + 1]byte
	copy(input[:], windowKeyDomain)
	copy(input[len(windowKeyDomain):], manifestDigest[:])
	for ordinal, file := range files {
		binary.BigEndian.PutUint32(input[len(windowKeyDomain)+sha256.Size:], uint32(ordinal))
		for side := range file.windowKeys {
			input[len(input)-1] = byte(side)
			file.windowKeys[side] = sha256.Sum256(input[:])
		}
	}
}

type capturedWindows struct {
	library *Library
	files   []verifiedBoundaries
}

func (w *capturedWindows) retain(file, side int, boundary verifiedBoundary) {
	size := int64(len(boundary.data))
	if size == 0 || size > MaxWindowBytes {
		return
	}
	budget := &w.library.windowBytes
	for used := budget.Load(); size <= windowCaptureLimit-used; used = budget.Load() {
		if budget.CompareAndSwap(used, used+size) {
			w.files[file][side] = verifiedBoundary{offset: boundary.offset, data: bytes.Clone(boundary.data)}
			return
		}
	}
}

func (w *capturedWindows) release() {
	var size int64
	for i := range w.files {
		for _, b := range w.files[i] {
			size += int64(len(b.data))
		}
		w.files[i] = verifiedBoundaries{}
	}
	w.library.windowBytes.Add(-size)
}

// saveWindows takes ownership of the capture if it starts a worker. Even a
// stalled store cannot delay admission beyond the budget or spawn unbounded
// workers. Each worker holds the byte reservation until it releases its data.
func (l *Library) saveWindows(ctx context.Context, files []*File, capture *capturedWindows) bool {
	if capture == nil || ctx.Err() != nil {
		return false
	}
	select {
	case l.windowSaves <- struct{}{}:
	default:
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, windowSaveTimeout)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer l.enqueueWindows(files)
		defer func() { <-l.windowSaves }()
		defer capture.release()
		for i, file := range files {
			for side, b := range capture.files[i] {
				if ctx.Err() != nil {
					return
				}
				if len(b.data) != 0 {
					if l.windowStore.Save(ctx, file.windowKeys[side], b.offset, b.data) {
						file.noteWindowCoverage(side, int64(len(b.data)))
					}
				}
			}
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return true
}

func (l *Library) readFilePayload(ctx context.Context, file *File, off, count int64, consume func([]byte, payloadSource) error) error {
	if l.windowStore == nil || count == 0 {
		return l.readPayload(ctx, file.spans, off, count, consume)
	}
	packed := packedMemberSize(file.Size, file.crypt)
	if off >= packed {
		return l.readPayload(ctx, file.spans, off, count, consume)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	end := off + min(count, packed-off)
	tailLimit := int64(MaxWindowBytes)
	if file.crypt != nil {
		tailLimit += WindowTailExtra
	}
	for side := range file.windowKeys {
		if (side == windowHead && off >= MaxWindowBytes) || (side == windowTail && end <= packed-tailLimit) {
			continue
		}
		lookup, cancel := context.WithTimeout(ctx, windowLoadTimeout)
		start, data, ok := l.windowStore.Load(lookup, file.windowKeys[side])
		ok = ok && lookup.Err() == nil
		cancel()
		if err := ctx.Err(); err != nil {
			return err
		}
		length := int64(len(data))
		if !ok || !validStoredWindow(file, side, start, length) {
			noteWindowLookup(false)
			file.summary().windowCoverage[side].Store(0)
			continue
		}
		file.summary().windowCoverage[side].Store(length)
		overlap := start < end && start+length > off
		noteWindowLookup(overlap)
		if !overlap {
			continue
		}
		if off < start {
			if err := l.readPayload(ctx, file.spans, off, start-off, consume); err != nil {
				return err
			}
			count -= start - off
			off = start
		}
		stop := min(end, start+length)
		if err := consume(data[off-start:stop-start], sourceDisk); err != nil {
			return err
		}
		count -= stop - off
		off = stop
		if count == 0 {
			return nil
		}
	}
	return l.readPayload(ctx, file.spans, off, count, consume)
}

// validStoredWindow bounds offsets and size independently of the store.
func validStoredWindow(file *File, side int, offset, length int64) bool {
	packed := packedMemberSize(file.Size, file.crypt)
	if length <= 0 || offset < 0 || offset > packed || length > packed-offset {
		return false
	}
	if side == windowHead {
		return offset == 0 && length <= MaxWindowBytes
	}
	limit := int64(MaxWindowBytes)
	if file.crypt != nil {
		limit += WindowTailExtra
	}
	return length <= limit && offset+length == packed
}

// All incarnations of a decoded layout share the published file's atomic
// coverage hints, including after eviction or a concurrent window save.
func (f *File) summary() *File {
	if f.release != nil {
		return f.release.Files[f.ordinal]
	}
	return f
}

// A successful Save may report coverage by a longer existing record.
func (f *File) noteWindowCoverage(side int, length int64) {
	coverage := &f.summary().windowCoverage[side]
	for known := coverage.Load(); known < length; known = coverage.Load() {
		if coverage.CompareAndSwap(known, length) {
			return
		}
	}
}

// coversPrefetch observes only geometry already loaded or saved by a read or
// fill. A later Load refreshes the hint after eviction or unavailable storage.
func (f *File) coversPrefetch(start, end int64) bool {
	head := f.summary().windowCoverage[windowHead].Load()
	if head >= end {
		return true
	}
	tail := f.summary().windowCoverage[windowTail].Load()
	packed := packedMemberSize(f.Size, f.crypt)
	return tail > 0 && packed-tail <= max(start, head)
}
