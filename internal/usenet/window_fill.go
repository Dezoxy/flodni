package usenet

import (
	"context"
	"errors"
)

type windowRange struct {
	start, end int64
}

func (r windowRange) size() int64 { return r.end - r.start }

type fillEdge struct {
	target, missing windowRange
	data            []byte
}

type fillPart struct {
	span, index int
	base        int64
}

type windowFill struct {
	worker  *windowWarmer
	file    *File
	edges   [2]fillEdge
	parts   []fillPart
	next    int
	saved   int
	starts  int
	bytes   int64
	partial bool
	recheck bool
}

func (f *windowFill) run(ctx context.Context) error {
	if f.file.release != nil && len(f.file.spans) == 0 {
		file, err := f.worker.library.resolveFile(ctx, f.file, false)
		if err != nil {
			return err
		}
		f.file = file
	}
	if f.parts == nil {
		if err := f.prepare(ctx); err != nil {
			return err
		}
	}
	if f.recheck && f.next < len(f.parts) {
		for side, edge := range f.edges {
			if edge.data != nil && !f.canSave(ctx, side, edge.target) {
				return errWindowSkipped
			}
		}
	}
	f.recheck = false
	for f.next < len(f.parts) {
		if err := ctx.Err(); err != nil {
			return err
		}
		part := f.parts[f.next]
		s := f.file.spans[part.span]
		expected := min(s.Stride, s.Size-int64(part.index)*s.Stride)
		if f.starts >= windowWarmParts || expected > windowWarmBytes-f.bytes {
			return errWindowSkipped
		}
		a, started, err := f.worker.fetcher.fetchWindow(ctx, s.IDs[part.index], int(expected))
		if started {
			f.starts++
			f.bytes += expected
			f.worker.starts.Add(1)
			f.worker.estimated.Add(uint64(expected))
			if err == nil {
				f.worker.fetched.Add(uint64(len(a.Data)))
			}
		}
		if err != nil {
			return err
		}
		if !validPart(a, part.index, len(s.IDs), s.Size, s.Stride) {
			return ErrUnsupported
		}
		f.copyPart(part, s, a)
		f.next++
	}
	for f.saved < len(f.edges) {
		if err := ctx.Err(); err != nil {
			return err
		}
		side := f.saved
		edge := f.edges[side]
		if edge.data != nil {
			save, cancel := context.WithTimeout(ctx, windowWarmSaveTimeout)
			ok := f.worker.store.Save(save, f.file.windowKeys[side], edge.target.start, edge.data)
			cancel()
			if !ok {
				return errors.New("Usenet window store declined save")
			}
			f.file.noteWindowCoverage(side, edge.target.size())
		}
		f.saved++
	}
	if f.partial {
		return errWindowSkipped
	}
	return nil
}

func (f *windowFill) canSave(ctx context.Context, side int, target windowRange) bool {
	probe, cancel := context.WithTimeout(ctx, windowLoadTimeout)
	defer cancel()
	return f.worker.capacity.CanSave(probe, f.file.windowKeys[side], target.start, target.size()) && probe.Err() == nil
}

// prepare subtracts both verified disk edges before planning requests.
// The unfilled part of each target is a single interval between them.
func (f *windowFill) prepare(ctx context.Context) error {
	packed := packedMemberSize(f.file.Size, f.file.crypt)
	remaining := packed
	for _, span := range f.file.spans {
		if !span.validSize() || span.Length > remaining {
			return ErrUnsupported
		}
		remaining -= span.Length
	}
	if packed == 0 || remaining != 0 {
		return ErrUnsupported
	}
	targets := startupWindows(f.file)
	var stored [2]verifiedBoundary
	for side := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		load, cancel := context.WithTimeout(ctx, windowLoadTimeout)
		start, data, ok := f.worker.store.Load(load, f.file.windowKeys[side])
		ok = ok && load.Err() == nil
		cancel()
		if ok && validStoredWindow(f.file, side, start, int64(len(data))) {
			stored[side] = verifiedBoundary{start, data}
			f.file.summary().windowCoverage[side].Store(int64(len(data)))
		} else {
			f.file.summary().windowCoverage[side].Store(0)
		}
	}
	var edges [2]fillEdge
	partial := false
	for side, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if target.size() <= 0 {
			continue
		}
		gap := target
		headEnd := int64(len(stored[windowHead].data))
		tailStart := stored[windowTail].offset
		gap.start = max(gap.start, headEnd)
		if len(stored[windowTail].data) > 0 {
			gap.end = min(gap.end, tailStart)
		}
		if gap.size() <= 0 {
			continue
		}
		if !f.canSave(ctx, side, target) {
			partial = true
			continue
		}
		edge := fillEdge{target: target, missing: gap, data: make([]byte, target.size())}
		for _, boundary := range stored {
			from := max(target.start, boundary.offset)
			to := min(target.end, boundary.offset+int64(len(boundary.data)))
			if from < to {
				copy(edge.data[from-target.start:to-target.start], boundary.data[from-boundary.offset:to-boundary.offset])
			}
		}
		edges[side] = edge
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	parts, ok := planWindowParts(f.file.spans, edges)
	if !ok || len(parts) == 0 {
		return errWindowSkipped
	}
	f.edges, f.parts, f.partial = edges, parts, partial
	return nil
}

// startupWindows returns packed offsets, even for an encrypted member.
func startupWindows(file *File) [2]windowRange {
	packed := packedMemberSize(file.Size, file.crypt)
	if packed <= MaxWindowBytes {
		return [2]windowRange{{0, packed}}
	}
	tail := file.Size - MaxWindowBytes
	if file.crypt != nil {
		tail = max((tail&^archiveBlockMask)-(archiveBlockMask+1), 0)
	}
	return [2]windowRange{{0, MaxWindowBytes}, {tail, packed}}
}

func planWindowParts(spans []span, edges [2]fillEdge) ([]fillPart, bool) {
	parts := make([]fillPart, 0)
	seen := make(map[[2]int]bool)
	var bytes int64
	for _, edge := range edges {
		gap := edge.missing
		if gap.size() <= 0 {
			continue
		}
		var base int64
		for i, s := range spans {
			if !s.validSize() {
				return nil, false
			}
			end := base + s.Length
			if gap.start < end && gap.end > base {
				first := (s.Offset + max(gap.start-base, 0)) / s.Stride
				last := (s.Offset + min(gap.end-base, s.Length) - 1) / s.Stride
				for at := first; at <= last; at++ {
					key := [2]int{i, int(at)}
					if seen[key] {
						continue
					}
					cost := min(s.Stride, s.Size-at*s.Stride)
					if len(parts) == windowWarmParts || cost > windowWarmBytes-bytes {
						return nil, false
					}
					seen[key] = true
					bytes += cost
					parts = append(parts, fillPart{i, int(at), base})
				}
			}
			if gap.end <= end {
				break
			}
			base = end
		}
	}
	return parts, true
}

func (f *windowFill) copyPart(part fillPart, s span, a Article) {
	from := part.base + max(a.Begin-s.Offset, 0)
	to := part.base + min(a.Begin+int64(len(a.Data))-s.Offset, s.Length)
	for _, edge := range f.edges {
		first := max(from, edge.missing.start)
		last := min(to, edge.missing.end)
		if first < last {
			at := first - part.base + s.Offset - a.Begin
			copy(edge.data[first-edge.target.start:last-edge.target.start], a.Data[at:at+last-first])
		}
	}
}
