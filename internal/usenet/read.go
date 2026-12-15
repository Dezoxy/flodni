package usenet

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"flodni/internal/mkvfilter"
)

// All parts except the final one must have the same decoded length.
func validGeometry(size, stride int64, parts int) bool {
	n := int64(parts)
	return n > 0 && n <= maxSegments && stride > 0 && stride <= MaxArticleBytes && size > (n-1)*stride && size <= n*stride
}

func validPart(a Article, index, total int, size, stride int64) bool {
	begin := int64(index) * stride
	return a.Part == index+1 && (a.Total == 0 || a.Total == total) && a.Size == size && a.Begin == begin && int64(len(a.Data)) == min(stride, size-begin)
}

func isMatroska(name string) bool { return strings.HasSuffix(strings.ToLower(name), ".mkv") }

func videoMagic(name string, data []byte) bool {
	if isMatroska(name) {
		return bytes.HasPrefix(data, []byte{0x1a, 0x45, 0xdf, 0xa3})
	}
	return len(data) >= 8 && string(data[4:8]) == "ftyp"
}

func (l *Library) probe(ctx context.Context, r *record) (Article, Article, error) {
	if err := ctx.Err(); err != nil {
		return Article{}, Article{}, err
	}
	first, err := l.source.Fetch(ctx, r.IDs[0])
	if err != nil {
		return Article{}, Article{}, fmt.Errorf("probe first article: %w", err)
	}
	r.Size, r.Stride = first.Size, int64(len(first.Data))
	n := len(r.IDs)
	if !validGeometry(r.Size, r.Stride, n) || !validPart(first, 0, n, r.Size, r.Stride) {
		return Article{}, Article{}, ErrUnsupported
	}
	// Stored volumes begin with an archive header. Check those separately
	// at the first member's payload offset.
	archive := archiveVolume.MatchString(r.Name)
	if !archive && !videoMagic(r.Name, first.Data) {
		return Article{}, Article{}, ErrUnsupported
	}
	last := first
	if n > 1 {
		last, err = l.source.Fetch(ctx, r.IDs[n-1])
		if err != nil {
			return Article{}, Article{}, fmt.Errorf("probe last article: %w", err)
		}
	}
	if !validPart(last, n-1, n, r.Size, r.Stride) {
		return Article{}, Article{}, ErrUnsupported
	}
	if r.verifyPlain && !archive {
		ends := verifiedBoundaries{{offset: first.Begin, data: first.Data}, {offset: last.Begin, data: last.Data}}
		if err := verifyPlainVideo(r.Name, r.Size, ends); err != nil {
			return Article{}, Article{}, err
		}
	}
	return first, last, nil
}

func verifyPlainVideo(name string, size int64, ends verifiedBoundaries) error {
	var err error
	if isMatroska(name) {
		err = mkvfilter.VerifyPlainMatroskaPrefix(ends[0].data, size)
	} else {
		err = mkvfilter.VerifyPlainMP4(ends, size)
	}
	if err != nil {
		return ErrUnsupported
	}
	return nil
}

type verifiedBoundary struct {
	offset int64
	data   []byte
}

// verifiedBoundaries never fetches an article or supplies bytes in the gap.
type verifiedBoundaries [2]verifiedBoundary

func (ends verifiedBoundaries) ReadAt(buf []byte, off int64) (int, error) {
	n := 0
	for _, boundary := range ends {
		if off >= boundary.offset && off-boundary.offset < int64(len(boundary.data)) {
			copied := copy(buf[n:], boundary.data[off-boundary.offset:])
			n += copied
			off += int64(copied)
		}
	}
	if n != len(buf) {
		return n, io.EOF
	}
	return n, nil
}

// ReadAt skips whole volumes locally. Check every fetched article before
// copying and stop at the span's end even when the article includes a footer.
func (l *Library) ReadAt(ctx context.Context, file *File, p []byte, off int64) (int, error) {
	if off < 0 || file == nil || len(file.spans) == 0 {
		return 0, os.ErrInvalid
	}
	fetch := l.source.Fetch
	if source, ok := l.source.(interface {
		FetchPlayback(context.Context, string) (Article, error)
	}); ok {
		fetch = source.FetchPlayback
	}
	n := 0
	for _, s := range file.spans {
		if off >= s.Length {
			off -= s.Length
			continue
		}
		pos, end := s.Offset+off, s.Offset+s.Length
		for pos < end && n < len(p) {
			if err := ctx.Err(); err != nil {
				return n, err
			}
			index := int(pos / s.Stride)
			a, err := fetch(ctx, s.IDs[index])
			if err != nil {
				return n, fmt.Errorf("read article: %w", err)
			}
			if !validPart(a, index, len(s.IDs), s.Size, s.Stride) {
				return n, ErrUnsupported
			}
			data := a.Data[pos-a.Begin : min(int64(len(a.Data)), end-a.Begin)]
			copied := copy(p[n:], data)
			pos += int64(copied)
			n += copied
		}
		if n == len(p) {
			return n, nil
		}
		off = 0
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}
