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
func (r record) validSize() bool {
	n := int64(len(r.IDs))
	return n > 0 && r.Stride > 0 && r.Stride <= MaxArticleBytes && r.Size > (n-1)*r.Stride && r.Size <= n*r.Stride
}

func validPart(a Article, index, total int, size, stride int64) bool {
	begin := int64(index) * stride
	return a.Part == index+1 && (a.Total == 0 || a.Total == total) && a.Size == size && a.Begin == begin && int64(len(a.Data)) == min(stride, size-begin)
}

func (l *Library) probe(ctx context.Context, r *record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	first, err := l.source.Fetch(ctx, r.IDs[0])
	if err != nil {
		return fmt.Errorf("probe first article: %w", err)
	}
	r.Size, r.Stride = first.Size, int64(len(first.Data))
	n := len(r.IDs)
	if !r.validSize() || !validPart(first, 0, n, r.Size, r.Stride) {
		return ErrUnsupported
	}
	if strings.HasSuffix(strings.ToLower(r.Name), ".mkv") {
		if !bytes.HasPrefix(first.Data, []byte{0x1a, 0x45, 0xdf, 0xa3}) {
			return ErrUnsupported
		}
	} else if len(first.Data) < 8 || string(first.Data[4:8]) != "ftyp" {
		return ErrUnsupported
	}
	if n > 1 {
		last, err := l.source.Fetch(ctx, r.IDs[n-1])
		if err != nil {
			return fmt.Errorf("probe last article: %w", err)
		}
		if !validPart(last, n-1, n, r.Size, r.Stride) {
			return ErrUnsupported
		}
	}
	return nil
}

// ReadAt checks every part before copying. The endpoint probes cannot prove
// that middle articles are present or that their offsets match the stride.
func (l *Library) ReadAt(ctx context.Context, file *File, p []byte, off int64) (int, error) {
	if off < 0 || file == nil || file.stride <= 0 {
		return 0, os.ErrInvalid
	}
	n := 0
	for n < len(p) {
		if off >= file.Size {
			return n, io.EOF
		}
		if err := ctx.Err(); err != nil {
			return n, err
		}
		index := int(off / file.stride)
		a, err := l.source.Fetch(ctx, file.ids[index])
		if err != nil {
			return n, fmt.Errorf("read article: %w", err)
		}
		if !validPart(a, index, len(file.ids), file.Size, file.stride) {
			return n, ErrUnsupported
		}
		copied := copy(p[n:], a.Data[off-a.Begin:])
		off += int64(copied)
		n += copied
	}
	return n, nil
}
