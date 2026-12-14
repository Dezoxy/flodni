package daemon

import (
	"context"
	"errors"
	"io"
	"time"

	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

const (
	subtitleLocalTimeLimit  = 2 * time.Second
	subtitleLocalReadLimit  = 8 << 20
	subtitleLocalPieceLimit = 4
	subtitleLocalPieceBytes = 32 << 20
)

var (
	errSubtitleLocalIdentity = errors.New("invalid subtitle metadata identity")
	errSubtitleLocalBudget   = errors.New("local subtitle metadata budget exhausted")
)

type subtitleStoredFile interface {
	PieceRange(off, n int64) (first, last, bytes int64, ok bool)
	PieceBytes(index int64) int64
	ReadAtVerified(ctx context.Context, dst []byte, off int64, read func(context.Context, int, int64, int64, []byte) (int, error)) (int, error)
}

// prepareSubtitleLocally is for warmup and maintenance workers. It may read
// stored metainfo and SSD windows. None of its sources wakes a torrent or
// requests pieces. A nil projection with no error is a valid no-edit plan.
func prepareSubtitleLocally(ctx context.Context, key subtitleFileKey, disk *warmup.DiskWarmupCache) (*mkvfilter.Projection, error) {
	if _, ok := subtitlePlanKeyDigest(key); !ok || key.size < 4 {
		return nil, errSubtitleLocalIdentity
	}
	key.hash = library.CanonicalHash(key.hash)
	ctx, cancel := context.WithTimeout(ctx, subtitleLocalTimeLimit)
	defer cancel()
	reader := subtitleLocalReader{ctx: ctx, key: key, resident: torr.ReadVerifiedResident}
	if disk != nil {
		reader.candidate = func(ctx context.Context, id int, size, offset int64, data []byte) (int, error) {
			return disk.ReadStoredCandidate(ctx, key.hash, id, size, offset, data)
		}
	}
	return reader.plan()
}

// One preparation owns this reader and the stored verifier's retained piece.
// The piece budget covers SSD data verified in this preparation. Resident
// metadata consumes only the parser's read budget because it was verified
// before the preparation started.
type subtitleLocalReader struct {
	ctx       context.Context
	key       subtitleFileKey
	resident  func(string, int, int64, int64, []byte) bool
	candidate func(context.Context, int, int64, int64, []byte) (int, error)
	stored    subtitleStoredFile

	readBytes  int64
	pieceBytes int64
	pieceReads int64
	lastPiece  int64
	hasPiece   bool
}

func (r *subtitleLocalReader) plan() (*mkvfilter.Projection, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	p, err := mkvfilter.Plan(r, r.key.size)
	if err != nil {
		return nil, err
	}
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	return p, nil
}

func (r *subtitleLocalReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.admitRead(p, off); err != nil || len(p) == 0 {
		return 0, err
	}
	if r.resident != nil && r.resident(r.key.hash, r.key.fileID, r.key.size, off, p) {
		if err := r.ctx.Err(); err != nil {
			clear(p)
			return 0, err
		}
		return len(p), nil
	}
	return r.readStored(p, off)
}

func (r *subtitleLocalReader) admitRead(p []byte, off int64) error {
	if err := r.ctx.Err(); err != nil {
		return err
	}
	if off < 0 || off > r.key.size-int64(len(p)) {
		return io.ErrUnexpectedEOF
	}
	if int64(len(p)) > subtitleLocalReadLimit-r.readBytes {
		return errSubtitleLocalBudget
	}
	r.readBytes += int64(len(p))
	return nil
}

func (r *subtitleLocalReader) readStored(p []byte, off int64) (int, error) {
	if r.candidate == nil {
		return 0, torr.ErrStoredPieceUnavailable
	}
	if r.stored == nil {
		file, err := torr.LoadStoredV1File(r.ctx, r.key.hash, r.key.fileID, r.key.size)
		if err != nil {
			return 0, err
		}
		r.stored = file
	}
	first, last, bytes, ok := r.stored.PieceRange(off, int64(len(p)))
	if !ok {
		return 0, torr.ErrStoredPieceUnavailable
	}
	pieces := last - first + 1
	// ReadAtVerified retains one piece. Adjacent small reads of that same piece
	// add no new verification work.
	if r.hasPiece && first == r.lastPiece {
		pieces--
		bytes -= r.stored.PieceBytes(first)
	}
	if pieces > subtitleLocalPieceLimit-r.pieceReads || bytes > subtitleLocalPieceBytes-r.pieceBytes {
		return 0, errSubtitleLocalBudget
	}
	r.pieceReads += pieces
	r.pieceBytes += bytes
	n, err := r.stored.ReadAtVerified(r.ctx, p, off, r.candidate)
	if err != nil || n != len(p) {
		clear(p)
		if err == nil {
			err = io.ErrUnexpectedEOF
		}
		return 0, err
	}
	if err := r.ctx.Err(); err != nil {
		clear(p)
		return 0, err
	}
	r.lastPiece, r.hasPiece = last, true
	return n, nil
}
