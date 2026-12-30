package usenet

import "context"

// PrefetchNext keeps the non-cancelable hint entry point for callers that do
// not track a reader lifetime.
func (l *Library) PrefetchNext(file *File, lastOffset int64) {
	l.PrefetchNextContext(context.Background(), file, lastOffset)
}

// PrefetchNextContext offers one next article after a successful sequential
// read. The caller cancels its reader-run context on a seek or close.
func (l *Library) PrefetchNextContext(ctx context.Context, file *File, lastOffset int64) {
	if ctx.Err() != nil || file == nil || lastOffset < 0 || lastOffset >= file.Size {
		return
	}
	file = l.cachedFile(file)
	if file == nil {
		return
	}
	if file.crypt != nil {
		// Playback consumes the full ciphertext block even when the caller
		// asks for only part of its plaintext.
		lastOffset |= archiveBlockMask
	}
	if lastOffset < file.summary().windowCoverage[windowHead].Load() {
		return
	}
	id, start, end := nextPayloadArticle(file.spans, lastOffset)
	if !validMessageID(id) || file.coversPrefetch(start, end) {
		return
	}
	if source, ok := l.source.(interface{ PrefetchContext(context.Context, string) }); ok {
		source.PrefetchContext(ctx, id)
	} else if source, ok := l.source.(interface{ Prefetch(string) }); ok && ctx.Done() == nil {
		source.Prefetch(id)
	}
}

// KeepPrefetchForRead keeps an already hinted article needed by a seek until
// the read finishes. Call before canceling the old reader run, and release
// after ReadAt. It neither starts network I/O nor looks up a disk record.
func (l *Library) KeepPrefetchForRead(ctx context.Context, file *File, off int64, size int) func() {
	source, ok := l.source.(interface {
		KeepPrefetch(context.Context, func(string) bool) func()
	})
	if !ok || ctx.Err() != nil || file == nil || off < 0 || off >= file.Size || size <= 0 {
		return func() {}
	}
	file = l.cachedFile(file)
	if file == nil {
		return func() {}
	}
	end := off + min(int64(size), file.Size-off)
	if file.crypt != nil {
		if packedMemberSize(file.Size, file.crypt) == 0 {
			return func() {}
		}
		off = max((off&^archiveBlockMask)-(archiveBlockMask+1), 0)
		end = (end + archiveBlockMask) &^ archiveBlockMask
	}
	return source.KeepPrefetch(ctx, func(id string) bool {
		return payloadUsesArticle(file.spans, off, end, id)
	})
}

func payloadUsesArticle(spans []span, off, end int64, id string) bool {
	for _, span := range spans {
		if !span.validSize() {
			return false
		}
		if off < span.Length {
			first := (span.Offset + off) / span.Stride
			last := (span.Offset + min(end, span.Length) - 1) / span.Stride
			for i := first; i <= last; i++ {
				if span.IDs[i] == id {
					return true
				}
			}
		}
		if end <= span.Length {
			return false
		}
		off = max(off-span.Length, 0)
		end -= span.Length
	}
	return false
}

// Work only from resolved spans. A hint must never trigger layout discovery.
func nextPayloadArticle(spans []span, off int64) (id string, start, end int64) {
	var base int64
	for i, s := range spans {
		if !s.validSize() {
			return "", 0, 0
		}
		if off >= s.Length {
			off -= s.Length
			base += s.Length
			continue
		}
		next := (s.Offset+off)/s.Stride + 1
		if next*s.Stride < s.Offset+s.Length {
			start := next*s.Stride - s.Offset
			return s.IDs[next], base + start, base + min(start+s.Stride, s.Length)
		}
		// Skip articles containing only a footer or the next volume's header.
		if i+1 < len(spans) && spans[i+1].validSize() {
			following := spans[i+1]
			index := following.Offset / following.Stride
			start := base + s.Length
			length := min((index+1)*following.Stride-following.Offset, following.Length)
			return following.IDs[index], start, start + length
		}
		break
	}
	return "", 0, 0
}
