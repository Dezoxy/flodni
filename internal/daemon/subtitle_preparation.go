package daemon

import (
	"context"
	"errors"
	"io"
	"iter"

	"flodni/internal/mkvfilter"
)

var errSubtitlePreparationStopped = errors.New("subtitle preparation stopped")

// subtitlePreparation keeps the parser's stack suspended at a metadata read.
// The cache gives it to one driver at a time. Only that driver holds a FUSE
// buffer, handle or reader slot, and only while it is serving the request.
type subtitlePreparation struct {
	next       func() (subtitleRange, bool)
	stop       func()
	pending    subtitleRange
	projection *mkvfilter.Projection
	err        error
	extended   bool
}

type subtitleRange struct {
	dst []byte // owned by the parser
	off int64
}

type subtitleYieldReader func(subtitleRange) bool

func (yield subtitleYieldReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) > 0 && !yield(subtitleRange{dst: p, off: off}) {
		return 0, errSubtitlePreparationStopped
	}
	return len(p), nil
}

func newSubtitlePreparation(size int64) *subtitlePreparation {
	p := &subtitlePreparation{}
	p.next, p.stop = iter.Pull(func(yield func(subtitleRange) bool) {
		p.projection, p.err = scanSubtitlePlan(subtitleYieldReader(yield), size, &p.extended)
	})
	return p
}

func (p *subtitlePreparation) resume(ctx context.Context, reader io.ReaderAt) (*mkvfilter.Projection, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if p.pending.dst == nil {
			r, more := p.next()
			if !more {
				p.next, p.stop = nil, nil
				return p.projection, p.err
			}
			p.pending = r
		}
		n, err := reader.ReadAt(p.pending.dst, p.pending.off)
		if err != nil || n != len(p.pending.dst) {
			clear(p.pending.dst)
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		p.pending = subtitleRange{} // the next call to next delivers these complete bytes
	}
}

func (p *subtitlePreparation) close() {
	if p != nil && p.stop != nil {
		p.stop()
		p.next, p.stop = nil, nil
		p.pending = subtitleRange{}
	}
}
