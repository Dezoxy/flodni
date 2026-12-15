package daemon

import (
	"context"
	"errors"

	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

type subtitlePeerLayout interface {
	subtitleStoredFile
	PieceSection(index int64) (off, size int64, ok bool)
}

type subtitlePeerSource interface {
	ReadResident(dst []byte, off int64) bool
	TriggerPiece(ctx context.Context, index int64) (issued bool, err error)
	PayloadBytes() (int64, bool)
	FinalPayloadBytes() (int64, bool)
	Current() bool
	Generation() <-chan struct{}
}

type subtitlePeerPassControls struct {
	reserve        func(pieceBytes int64, willWake bool, observed int64, unknown bool) error
	reserveMetered func(pieceBytes int64, willWake bool, sample func() (int64, bool)) error
	wake           func(context.Context, func(context.Context) (<-chan struct{}, error)) error
	check          func(context.Context) error
}

type subtitlePeerAttempt struct {
	Observed int64
	Unknown  bool
	Issued   bool
	UsedLive bool
}

// prepareSubtitleWithPeers builds one plan for explicitly admitted maintenance.
// Observed is the incoming payload delta of the shared torrent generation, from
// just before demand (after a wake, if one was needed) through reader cleanup.
// Unknown means a piece demand could have started without a usable meter.
func prepareSubtitleWithPeers(ctx context.Context, key subtitleFileKey, disk *warmup.DiskWarmupCache, controls subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error) {
	if _, ok := subtitlePlanKeyDigest(key); !ok || key.size < 4 {
		return nil, subtitlePeerAttempt{}, errSubtitleLocalIdentity
	}
	if _, ok := ctx.Deadline(); !ok || controls.reserve == nil {
		return nil, subtitlePeerAttempt{}, errSubtitleLocalBudget
	}
	key.hash = library.CanonicalHash(key.hash)
	policy := backgroundWarmContext(key.hash)
	if warmContextBlocked(policy) {
		return nil, subtitlePeerAttempt{}, subtitleWarmPolicy
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if policy != nil {
		stop := context.AfterFunc(policy, func() { cancel(subtitleWarmPolicy) })
		defer stop()
	}
	var file *torr.StoredV1File
	r := subtitlePeerReader{
		local:    subtitleLocalReader{ctx: ctx, key: key, resident: torr.ReadVerifiedResident},
		policy:   policy,
		controls: controls,
		load: func() (subtitlePeerLayout, error) {
			var err error
			file, err = torr.LoadStoredV1File(ctx, key.hash, key.fileID, key.size)
			if err != nil {
				return nil, err
			}
			return file, nil
		},
		open: func() (subtitlePeerSource, error) {
			source, err := torr.OpenStoredV1Peer(ctx, file)
			if err != nil {
				return nil, err
			}
			return source, nil
		},
	}
	if client, ok := nativeBridge.(interface {
		WakeStoredForSubtitlePass(context.Context, string) (<-chan struct{}, error)
	}); ok {
		r.canWake = torr.SubtitlePassCanWake
		r.wake = func(ctx context.Context) (<-chan struct{}, error) {
			return client.WakeStoredForSubtitlePass(ctx, key.hash)
		}
	}
	if disk != nil {
		r.local.candidate = func(ctx context.Context, id int, size, offset int64, data []byte) (int, error) {
			return disk.ReadStoredCandidate(ctx, key.hash, id, size, offset, data)
		}
	}
	return r.plan()
}

type subtitlePeerPiece struct {
	index     int64
	requested bool
}

type subtitlePeerReader struct {
	local    subtitleLocalReader
	policy   context.Context
	load     func() (subtitlePeerLayout, error)
	open     func() (subtitlePeerSource, error)
	canWake  func() bool
	wake     func(context.Context) (<-chan struct{}, error)
	controls subtitlePeerPassControls

	layout subtitlePeerLayout
	source subtitlePeerSource
	pieces [subtitleLocalPieceLimit]subtitlePeerPiece
	used   int
	bytes  int64

	started      bool
	created      <-chan struct{}
	before       int64
	measured     bool
	admissionErr error
}

func (r *subtitlePeerReader) plan() (*mkvfilter.Projection, subtitlePeerAttempt, error) {
	if err := r.check(); err != nil {
		return nil, subtitlePeerAttempt{}, err
	}
	p, err := mkvfilter.Plan(r, r.local.key.size)
	observed, unknown := r.observation()
	attempt := subtitlePeerAttempt{
		Observed: observed, Unknown: unknown, Issued: r.started, UsedLive: r.started && r.created == nil,
	}
	if stop := r.check(); stop != nil {
		err = stop
	}
	if err != nil {
		return nil, attempt, err
	}
	return p, attempt, nil
}

func (r *subtitlePeerReader) check() error {
	if r.admissionErr != nil {
		return r.admissionErr
	}
	if err := context.Cause(r.local.ctx); err != nil {
		return err
	}
	if warmContextBlocked(r.policy) {
		return subtitleWarmPolicy
	}
	return nil
}

func (r *subtitlePeerReader) observation() (int64, bool) {
	if !r.started {
		return 0, false
	}
	if !r.measured || r.source == nil {
		return 0, true
	}
	after, ok := r.source.FinalPayloadBytes()
	if !ok || after < r.before {
		return 0, true
	}
	return after - r.before, false
}

func (r *subtitlePeerReader) ReadAt(p []byte, off int64) (int, error) {
	if err := r.check(); err != nil {
		return 0, err
	}
	if err := r.local.admitRead(p, off); err != nil || len(p) == 0 {
		return 0, err
	}
	if r.readResident(p, off) {
		if err := r.check(); err != nil {
			clear(p)
			return 0, err
		}
		return len(p), nil
	}
	if r.layout == nil {
		layout, err := r.load()
		if err != nil {
			return 0, err
		}
		r.layout, r.local.stored = layout, layout
	}
	first, last, _, ok := r.layout.PieceRange(off, int64(len(p)))
	if !ok {
		return 0, torr.ErrStoredPieceUnavailable
	}
	pos := off
	for index := first; index <= last; index++ {
		begin, size, ok := r.layout.PieceSection(index)
		end := min(begin+size, off+int64(len(p)))
		if !ok || begin > pos || end <= pos {
			clear(p)
			return 0, torr.ErrStoredPieceUnavailable
		}
		if err := r.readPiece(p[pos-off:end-off], pos, index); err != nil {
			clear(p)
			return 0, err
		}
		pos = end
	}
	if pos-off != int64(len(p)) {
		clear(p)
		return 0, torr.ErrStoredPieceUnavailable
	}
	if err := r.check(); err != nil {
		clear(p)
		return 0, err
	}
	return len(p), nil
}

func (r *subtitlePeerReader) readResident(p []byte, off int64) bool {
	if r.source != nil {
		return r.source.ReadResident(p, off)
	}
	key := r.local.key
	return r.local.resident != nil && r.local.resident(key.hash, key.fileID, key.size, off, p)
}

func (r *subtitlePeerReader) readPiece(p []byte, off, index int64) error {
	if err := r.check(); err != nil {
		return err
	}
	if r.readResident(p, off) {
		return nil
	}
	size := r.layout.PieceBytes(index)
	piece, err := r.admitPiece(index, size)
	if err != nil {
		return err
	}
	// A slice spanning both an SSD hit and a miss only triggers the
	// latter piece. The local verifier has its own SSD work limit.
	if _, err := r.local.readStored(p, off); !errors.Is(err, torr.ErrStoredPieceUnavailable) {
		return err
	}
	if piece.requested {
		return torr.ErrStoredPieceUnavailable
	}
	return r.fetchPiece(p, off, size, piece)
}

func (r *subtitlePeerReader) admitPiece(index, size int64) (*subtitlePeerPiece, error) {
	for i := range r.pieces[:r.used] {
		if r.pieces[i].index == index {
			return &r.pieces[i], nil
		}
	}
	if size <= 0 || r.used >= len(r.pieces) || size > subtitleLocalPieceBytes-r.bytes {
		return nil, errSubtitleLocalBudget
	}
	p := &r.pieces[r.used]
	p.index = index
	r.used++
	r.bytes += size
	return p, nil
}

func (r *subtitlePeerReader) fetchPiece(p []byte, off, size int64, piece *subtitlePeerPiece) error {
	if err := r.check(); err != nil {
		return err
	}
	if r.source == nil {
		source, err := r.open()
		if err != nil && (!errors.Is(err, torr.ErrStoredPeerNotLive) || r.wake == nil || r.controls.wake == nil) {
			if errors.Is(err, torr.ErrTorrentLifecycleBusy) {
				r.admissionErr = err
			}
			return err
		}
		r.source = source
	}
	if r.source != nil {
		if !r.source.Current() {
			return torr.ErrStoredPieceUnavailable
		}
		if r.source.ReadResident(p, off) {
			return nil
		}
	}
	if err := r.check(); err != nil {
		return err
	}
	if r.source == nil && r.canWake != nil && !r.canWake() {
		r.admissionErr = torr.ErrTorrentLifecycleBusy
		return r.admissionErr
	}
	// A debit must be durable before wake or demand. A worker waiting for
	// shared tokens samples the same source again before it commits a grant.
	var err error
	if r.controls.reserveMetered != nil {
		err = r.controls.reserveMetered(size, r.source == nil, r.observation)
	} else {
		observed, unknown := r.observation()
		err = r.controls.reserve(size, r.source == nil, observed, unknown)
	}
	if err != nil {
		r.admissionErr = err
		return err
	}
	piece.requested = true
	if err := r.check(); err != nil {
		return err
	}
	if r.source == nil {
		wake := func(ctx context.Context) (<-chan struct{}, error) {
			if err := r.checkPeerAction(ctx); err != nil {
				return nil, err
			}
			created, err := r.wake(ctx)
			r.created = created
			return created, err
		}
		if err := r.controls.wake(r.local.ctx, wake); err != nil {
			r.admissionErr = err // a parser fallback must not start another wake
			return err
		}
		source, err := r.open()
		if err != nil {
			r.admissionErr = err
			return err
		}
		if r.created != nil && source.Generation() != r.created {
			r.admissionErr = torr.ErrStoredPieceUnavailable
			return r.admissionErr
		}
		r.source = source
	}
	if !r.measured {
		r.before, r.measured = r.source.PayloadBytes()
		if !r.measured {
			return torr.ErrStoredPieceUnavailable
		}
	}
	if r.source.ReadResident(p, off) {
		return nil
	}
	if err := r.checkPeerAction(r.local.ctx); err != nil {
		return err
	}
	issued, err := r.source.TriggerPiece(r.local.ctx, piece.index)
	r.started = r.started || issued
	if err != nil {
		if errors.Is(err, torr.ErrTorrentLifecycleBusy) {
			r.admissionErr = err
		}
		return err
	}
	if err := r.check(); err != nil {
		return err
	}
	if !r.source.ReadResident(p, off) {
		return torr.ErrStoredPieceUnavailable
	}
	return nil
}

func (r *subtitlePeerReader) checkPeerAction(ctx context.Context) error {
	if err := r.check(); err != nil {
		return err
	}
	if err := context.Cause(ctx); err != nil {
		r.admissionErr = err
		return err
	}
	if r.controls.check != nil {
		if err := r.controls.check(ctx); err != nil {
			r.admissionErr = err
			return err
		}
	}
	return nil
}
