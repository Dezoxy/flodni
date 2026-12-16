package usenet

import (
	"context"
	"errors"
	"fmt"
	"io"

	"flodni/internal/mkvfilter"
)

// A tagged direct file may need one more article for the parser's metadata
// read. Large strides keep the original endpoint-only admission policy.
const maxPlainContinuationBytes = 1 << 20

func (l *Library) verifyDirectPlainVideo(ctx context.Context, r *record, first, last Article) error {
	size := r.Size
	ends := []verifiedBoundary{{offset: first.Begin, data: first.Data}, {offset: last.Begin, data: last.Data}}
	matroska := isMatroska(r.Name)
	gap := &plainMetadataReader{boundaries: ends, missing: -1}
	var err error
	if matroska {
		err = mkvfilter.VerifyPlainMatroskaPrefix(first.Data, size)
	} else {
		err = mkvfilter.VerifyPlainMP4(gap, size)
	}
	if err == nil {
		return nil
	}
	if !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) ||
		len(r.IDs) < 2 || r.Stride > maxPlainContinuationBytes {
		return reject(reasonPlainVideo, ErrUnsupported)
	}

	index := 1
	if !matroska {
		if gap.missing < r.Stride || gap.missing >= last.Begin {
			return reject(reasonPlainVideo, ErrUnsupported)
		}
		index = int(gap.missing / r.Stride)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	extra := last
	if index != len(r.IDs)-1 {
		extra, err = l.source.Fetch(ctx, r.IDs[index])
		if err != nil {
			return fmt.Errorf("probe continuation article: %w", err)
		}
	}
	if !validPart(extra, index, len(r.IDs), size, r.Stride) {
		return reject(reasonBoundaryGeometry, ErrUnsupported)
	}
	if matroska {
		prefix := append(first.Data[:len(first.Data):len(first.Data)], extra.Data...)
		err = mkvfilter.VerifyPlainMatroskaPrefix(prefix, size)
	} else {
		gap.boundaries = []verifiedBoundary{ends[0], {offset: extra.Begin, data: extra.Data}, ends[1]}
		err = mkvfilter.VerifyPlainMP4(gap, size)
	}
	if err != nil {
		return reject(reasonPlainVideo, ErrUnsupported)
	}
	return nil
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
