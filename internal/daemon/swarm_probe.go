package daemon

import (
	"context"
	"errors"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
)

type swarmProbeStore interface {
	RecordProbeFailure(context.Context, string, string, time.Time, time.Time) (bool, error)
	RecordSwarmRead(string, time.Time) error
}

type swarmProbe struct {
	store            swarmProbeStore
	wake             func(context.Context, string) error
	read             func(context.Context, library.Item, int64, []byte) (torr.ProbeRead, error)
	now              func() time.Time
	verificationOnly bool
}

func newSwarmProbe(client *native.NativeClient, store swarmProbeStore, requireStoredPath bool) func(context.Context, library.Item) library.ProbeResult {
	p := swarmProbe{
		store: store,
		wake:  client.WakeStoredForProbe,
		read: func(ctx context.Context, item library.Item, off int64, b []byte) (torr.ProbeRead, error) {
			t := torr.PeekTorrent(item.Hash)
			if requireStoredPath {
				if t == nil || !probeFileMatches(item, filesFromStats(t.Status().FileStats)) {
					return torr.ProbeRead{}, torr.ErrProbeFile
				}
			}
			return t.ProbeRange(ctx, item.FileIndex, item.Size, off, b, sessionVerdictFloor)
		},
		now:              time.Now,
		verificationOnly: requireStoredPath,
	}
	return func(ctx context.Context, item library.Item) library.ProbeResult {
		start := time.Now()
		result := p.run(ctx, item)
		swarmProbeMetrics.observe(result, time.Since(start))
		return result
	}
}

// Compare the exact engine path as well as size and ID: waking a torrent can
// expose a file list whose numbering differs from its stored record.
func probeFileMatches(item library.Item, files []library.TorrentFile) bool {
	for _, file := range files {
		if file.Index == item.FileIndex {
			return item.Path != "" && file.Path == item.Path && file.Length == item.Size
		}
	}
	return false
}

func inconclusive(reason string) library.ProbeResult {
	return library.ProbeResult{Outcome: "inconclusive", Reason: reason}
}

// run never opens the mount or a playback session. A complete range already
// in RAM, a stalled wake and a canceled or partly answered read all leave the
// streak alone. A verdict on a missing swarm needs a full data-read deadline.
func (p swarmProbe) run(ctx context.Context, item library.Item) library.ProbeResult {
	if p.store == nil && !p.verificationOnly {
		return inconclusive("store_error")
	}
	if item.Size <= 0 || item.FileIndex <= 0 {
		return inconclusive("invalid")
	}
	if ctx.Err() != nil {
		return inconclusive("canceled")
	}
	if hashConfirmed(item.Hash) {
		return inconclusive("busy")
	}
	start := p.now()
	err := p.wake(ctx, item.Hash)
	switch {
	case ctx.Err() != nil:
		return inconclusive("canceled")
	case errors.Is(err, native.ErrNotStored):
		return inconclusive("not_stored")
	case errors.Is(err, native.ErrStoreUnavailable):
		return inconclusive("store_error")
	case errors.Is(err, native.ErrInvalidRecord), errors.Is(err, native.ErrInvalidWake):
		return inconclusive("invalid")
	case err != nil:
		return inconclusive("unavailable")
	}
	const block = 1 << 20
	off := item.Size / 2 / block * block
	buf := make([]byte, min(int64(block), item.Size-off))
	result, err := p.read(ctx, item, off, buf)
	now := p.now()
	switch {
	case ctx.Err() != nil:
		return inconclusive("canceled")
	case errors.Is(err, torr.ErrProbeFile):
		return inconclusive("invalid")
	case result.Cached:
		return inconclusive("cached")
	case err == nil && result.Bytes == len(buf):
		if !result.Verified || !result.Progress {
			return inconclusive("unverified")
		}
		if !p.verificationOnly {
			if err := p.store.RecordSwarmRead(item.Hash, now); err != nil {
				return inconclusive("store_error")
			}
		}
		return library.ProbeResult{Outcome: "served", Reason: "verified"}
	case result.Bytes > 0 || result.Progress:
		return inconclusive("partial")
	case !errors.Is(err, context.DeadlineExceeded) || result.ReadTime < sessionVerdictFloor:
		return inconclusive("unavailable")
	case hashConfirmed(item.Hash):
		return inconclusive("busy")
	}
	if p.verificationOnly {
		// A failed repair verification must not become negative evidence
		// against every filed episode of the same release.
		return inconclusive("unavailable")
	}
	reason := failReasonTimeout
	if result.Peers == 0 {
		reason = failReasonNoPeers
	}
	recorded, err := p.store.RecordProbeFailure(ctx, item.Hash, reason, start, now)
	if err != nil {
		return inconclusive("store_error")
	}
	if !recorded {
		return inconclusive("busy")
	}
	countDeadSwarmVerdict(reason, failSourceProbe)
	return library.ProbeResult{Outcome: "failed", Reason: reason}
}
