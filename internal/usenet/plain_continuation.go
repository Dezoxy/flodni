package usenet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"flodni/internal/mkvfilter"
)

// A direct clear-video proof may fetch at most two interior articles. Each
// has the full stride, so charge the decoded byte budget before each fetch.
const maxPlainContinuationBytes = 1 << 20

func (l *Library) verifyDirectPlainVideo(ctx context.Context, r *record, first, last Article) error {
	matroska := isMatroska(r.Name)
	prefix := first.Data[:len(first.Data):len(first.Data)] // never append into the provider cache
	gap := plainMetadataReader{boundaries: []verifiedBoundary{{first.Begin, first.Data}, {last.Begin, last.Data}}}
	remaining := min(2, maxPlainContinuationBytes/r.Stride)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		if matroska {
			err = mkvfilter.VerifyPlainMatroskaPrefix(prefix, r.Size)
			gap.missing = int64(len(prefix))
		} else {
			gap.missing = -1
			err = mkvfilter.VerifyPlainMP4(&gap, r.Size)
		}
		if err == nil {
			return nil
		}
		if !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) ||
			gap.missing < r.Stride || gap.missing >= r.Size || r.Stride > maxPlainContinuationBytes {
			break
		}

		// Matroska needs a contiguous prefix. Its next part may already be
		// the verified tail. MP4 reads both endpoints from the outset.
		index := int(gap.missing / r.Stride)
		if matroska && index == len(r.IDs)-1 {
			prefix = append(prefix, last.Data...)
			continue
		}
		// MP4 may seek backwards. Keep the verified ranges ordered for
		// ReadAt and never fetch an article that already covers the gap.
		pos, known := slices.BinarySearchFunc(gap.boundaries, int64(index)*r.Stride, func(b verifiedBoundary, off int64) int {
			return cmp.Compare(b.offset, off)
		})
		if remaining == 0 || known {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		remaining--
		extra, err := l.source.Fetch(ctx, r.IDs[index])
		if err != nil {
			return fmt.Errorf("probe continuation article: %w", err)
		}
		if !validPart(extra, index, len(r.IDs), r.Size, r.Stride) {
			return reject(reasonBoundaryGeometry, ErrUnsupported)
		}
		if matroska {
			prefix = append(prefix, extra.Data...)
		} else {
			gap.boundaries = slices.Insert(gap.boundaries, pos, verifiedBoundary{extra.Begin, extra.Data})
		}
	}
	return reject(reasonPlainVideo, ErrUnsupported)
}

// The reader exposes only the verified endpoint and continuation ranges.
// Its missing offset records precisely where the parser reached a gap.
type plainMetadataReader struct {
	boundaries []verifiedBoundary
	missing    int64
}

func (r *plainMetadataReader) ReadAt(buf []byte, off int64) (int, error) {
	n := 0
	for _, boundary := range r.boundaries {
		if off >= boundary.offset && off-boundary.offset < int64(len(boundary.data)) {
			copied := copy(buf[n:], boundary.data[off-boundary.offset:])
			n += copied
			off += int64(copied)
		}
	}
	if n != len(buf) {
		r.missing = off
		return n, io.EOF
	}
	return n, nil
}
