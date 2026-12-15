package usenet

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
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

func videoMagic(name string, data []byte) bool {
	if strings.HasSuffix(strings.ToLower(name), ".mkv") {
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
	if !archiveVolume.MatchString(r.Name) && !videoMagic(r.Name, first.Data) {
		return Article{}, Article{}, ErrUnsupported
	}
	if n == 1 {
		return first, first, nil
	}
	last, err := l.source.Fetch(ctx, r.IDs[n-1])
	if err != nil {
		return Article{}, Article{}, fmt.Errorf("probe last article: %w", err)
	}
	if !validPart(last, n-1, n, r.Size, r.Stride) {
		return Article{}, Article{}, ErrUnsupported
	}
	return first, last, nil
}

// ReadAt skips whole volumes locally. Check every fetched article before
// copying and stop at the span's end even when the article includes a footer.
func (l *Library) ReadAt(ctx context.Context, file *File, p []byte, off int64) (int, error) {
	if off < 0 || file == nil || len(file.spans) == 0 {
		return 0, os.ErrInvalid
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
			a, err := l.source.Fetch(ctx, s.IDs[index])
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
