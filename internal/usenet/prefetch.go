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
	if id := nextPayloadArticle(file.spans, lastOffset); validMessageID(id) {
		source.Prefetch(id)
	}
}

// Work only from resolved spans. A hint must never trigger layout discovery.
func nextPayloadArticle(spans []span, off int64) string {
	for i, s := range spans {
		if !s.validSize() {
			return ""
		}
		if off >= s.Length {
			off -= s.Length
			continue
		}
		next := (s.Offset+off)/s.Stride + 1
		if next*s.Stride < s.Offset+s.Length {
			return s.IDs[next]
		}
		// Skip articles containing only a footer or the next volume's header.
		if i+1 < len(spans) && spans[i+1].validSize() {
			following := spans[i+1]
			return following.IDs[following.Offset/following.Stride]
		}
		return ""
	}
	return ""
}
