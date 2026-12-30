package usenet

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"flodni/internal/mkvfilter"

	"github.com/javi11/nntppool/v5"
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

func (l *Library) probe(ctx context.Context, r *record, admission nzbAdmission) (Article, Article, error) {
	if err := ctx.Err(); err != nil {
		return Article{}, Article{}, err
	}
	var index par2Index
	if admission.indexID != "" {
		var err error
		index, err = l.fetchPAR2Index(ctx, admission.indexID)
		if err != nil {
			return Article{}, Article{}, err
		}
		r.Name = index.name
	}
	first, err := l.source.Fetch(ctx, r.IDs[0])
	if err != nil {
		return Article{}, Article{}, fmt.Errorf("probe first article: %w", err)
	}
	r.Size, r.Stride = first.Size, int64(len(first.Data))
	n := len(r.IDs)
	if !validGeometry(r.Size, r.Stride, n) || !validPart(first, 0, n, r.Size, r.Stride) {
		return Article{}, Article{}, reject(reasonBoundaryGeometry, ErrUnsupported)
	}
	if admission.indexID != "" && !index.matches(r.Size, first.Data) {
		return Article{}, Article{}, opaqueMismatch()
	}
	// Stored volumes begin with an archive header. Check those separately
	// at the first member's payload offset.
	archive := archiveVolume.MatchString(r.Name)
	if !archive && !videoMagic(r.Name, first.Data) {
		return Article{}, Article{}, reject(reasonBoundaryVideo, ErrUnsupported)
	}
	last := first
	if n > 1 {
		last, err = l.source.Fetch(ctx, r.IDs[n-1])
		if err != nil {
			return Article{}, Article{}, fmt.Errorf("probe last article: %w", err)
		}
	}
	if !validPart(last, n-1, n, r.Size, r.Stride) {
		return Article{}, Article{}, reject(reasonBoundaryGeometry, ErrUnsupported)
	}
	if admission.indexID != "" && n > 1 {
		if !index.matchesSlices(first.Data, last.Data) || (n == 2 && !index.matchesPair(first.Data, last.Data)) {
			return Article{}, Article{}, opaqueMismatch()
		}
	}
	if admission.verifyPlain && !archive {
		if err := l.verifyDirectPlainVideo(ctx, r, first, last); err != nil {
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
		return reject(reasonPlainVideo, ErrUnsupported)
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
	n, _, err := l.ReadAtWithSources(ctx, file, p, off)
	return n, err
}

// ReadSources attributes only the bytes copied into one caller's buffer.
// Shared downloads and encrypted reads cannot be assigned a single source.
type ReadSources struct {
	RAMBytes, DiskBytes, NetworkBytes, UnknownBytes int64
}

// ReadAtWithSources includes any partial result. The caller decides whether
// it can return those bytes to the reader.
func (l *Library) ReadAtWithSources(ctx context.Context, file *File, p []byte, off int64) (int, ReadSources, error) {
	var sources ReadSources
	if off < 0 || file == nil {
		return 0, sources, os.ErrInvalid
	}
	if len(p) > 0 {
		defer l.HoldWindowWarmup()()
	}
	file, err := l.resolveFile(ctx, file, false)
	if err != nil {
		return 0, sources, err
	}
	if file.crypt != nil {
		n, err := l.readEncryptedAt(ctx, file, p, off)
		noteServed(sourceUnknown, n)
		sources.UnknownBytes = int64(n)
		return n, sources, err
	}
	n := 0
	err = l.readFilePayload(ctx, file, off, int64(len(p)), func(data []byte, source payloadSource) error {
		copied := copy(p[n:], data)
		n += copied
		switch source {
		case sourceRAM:
			sources.RAMBytes += int64(copied)
		case sourceDisk:
			sources.DiskBytes += int64(copied)
		case sourceNetwork:
			sources.NetworkBytes += int64(copied)
		default:
			sources.UnknownBytes += int64(copied)
		}
		noteServed(source, copied)
		return nil
	})
	return n, sources, err
}

func (l *Library) playbackArticle(ctx context.Context, id string) (Article, payloadSource, error) {
	if p, ok := l.source.(*Provider); ok {
		return p.fetch(ctx, id, nntppool.LanePriority)
	}
	fetch := l.source.Fetch
	if source, ok := l.source.(interface {
		FetchPlayback(context.Context, string) (Article, error)
	}); ok {
		fetch = source.FetchPlayback
	}
	a, err := fetch(ctx, id)
	return a, sourceUnknown, err
}

// readPayload walks the packed member in stream order, supplying each selected
// article slice once. The slices remain owned by the fetcher and read-only.
func (l *Library) readPayload(ctx context.Context, spans []span, off, count int64, consume func([]byte, payloadSource) error) error {
	if count == 0 {
		return nil
	}
	for _, s := range spans {
		if off >= s.Length {
			off -= s.Length
			continue
		}
		pos, end := s.Offset+off, s.Offset+s.Length
		for pos < end {
			if err := ctx.Err(); err != nil {
				return err
			}
			index := int(pos / s.Stride)
			a, source, err := l.playbackArticle(ctx, s.IDs[index])
			if err != nil {
				return fmt.Errorf("read article: %w", err)
			}
			if !validPart(a, index, len(s.IDs), s.Size, s.Stride) {
				return ErrUnsupported
			}
			start := pos - a.Begin
			next := min(end-pos, int64(len(a.Data))-start, count)
			if err := consume(a.Data[start:start+next], source); err != nil {
				return err
			}
			count -= next
			if count == 0 {
				return nil
			}
			pos += next
		}
		off = 0
	}
	return io.EOF
}
