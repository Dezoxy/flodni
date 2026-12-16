package usenet

// PrefetchNext hints one article after a sequential read. lastOffset is the
// last byte already served. Providers without a nonblocking hint do nothing.
func (l *Library) PrefetchNext(file *File, lastOffset int64) {
	source, ok := l.source.(interface{ Prefetch(string) })
	if !ok || file == nil || lastOffset < 0 || lastOffset >= file.Size {
		return
	}
	if file.crypt != nil {
		// Playback consumes the full ciphertext block even when the caller
		// asks for only part of its plaintext.
		lastOffset |= archiveBlockMask
	}
	id, start, end := nextPayloadArticle(file.spans, lastOffset)
	if validMessageID(id) && !file.coversPrefetch(start, end) {
		source.Prefetch(id)
	}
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
