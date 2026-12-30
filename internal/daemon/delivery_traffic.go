package daemon

import (
	"context"
	"sync/atomic"
)

// deliveryStats counts bytes returned by successful FUSE reads, including
// scans. A torrent's answering path says nothing about network traffic:
// even FetchBlock can serve data already resident in the engine.
type deliveryStats struct {
	TorrentBytes, UsenetBytes                  int64
	RAMBytes, WarmupHeadBytes, WarmupTailBytes int64
	RollingBytes                               int64
	FetchBytes, UnknownBytes                   int64
	UsenetRAMBytes, UsenetDiskBytes            int64
	UsenetNetworkBytes, UsenetUnknownBytes     int64
}

const srcUnknown = srcFetchBlock + 1

type torrentDelivery [srcUnknown + 1]atomic.Int64

var (
	deliveredTorrent torrentDelivery
	deliveredUsenet  struct {
		ram, disk, network, unknown atomic.Int64
	}
)

func (d *torrentDelivery) snapshot() deliveryStats {
	s := deliveryStats{
		RAMBytes:        d[srcRACacheHit].Load(),
		RollingBytes:    d[srcRollingHit].Load(),
		WarmupHeadBytes: d[srcWarmupHead].Load(),
		WarmupTailBytes: d[srcWarmupTail].Load(),
		FetchBytes:      d[srcFetchBlock].Load(),
		UnknownBytes:    d[srcUnknown].Load(),
	}
	// Sum these same observations so concurrent reads cannot skew the split.
	s.TorrentBytes = s.RAMBytes + s.RollingBytes + s.WarmupHeadBytes + s.WarmupTailBytes + s.FetchBytes + s.UnknownBytes
	return s
}

func deliverySnapshot() deliveryStats {
	s := deliveredTorrent.snapshot()
	s.UsenetRAMBytes = deliveredUsenet.ram.Load()
	s.UsenetDiskBytes = deliveredUsenet.disk.Load()
	s.UsenetNetworkBytes = deliveredUsenet.network.Load()
	s.UsenetUnknownBytes = deliveredUsenet.unknown.Load()
	s.UsenetBytes = s.UsenetRAMBytes + s.UsenetDiskBytes + s.UsenetNetworkBytes + s.UsenetUnknownBytes
	return s
}

func (s *TTFFSession) deliverySnapshot() deliveryStats {
	return s.delivered.snapshot()
}

// A read may be repaired by a different path, or discarded after TTFF
// recorded its parts. Keep the answering session with each part so a close
// and reopen during repair cannot transfer credit to the newer session.
type deliveryPart struct {
	session *TTFFSession
	src     ttffSource
	n       int
}

type deliveryKey struct{}

// The original read and its bounded refills run serially in one request.
// Concurrent reads of the same handle each have their own request.
type deliveryRequest struct {
	request         *torrentRead // shared by the initial read and its bounded refills
	openID          uint64       // immutable originating handle, even across a session change
	off, startedAt  int64        // original FUSE request, including all its refills
	owner           *TTFFSession // captured before dispatch, including delayed checked work
	ownerResolved   bool         // if true, nil is final too
	failed          atomic.Bool
	resultOrder     atomic.Uint64
	failureInterval atomic.Pointer[playReads]
	completedAt     int64 // set only when committing successful parts
	// A checked read completes the request, possibly from both windows and the engine.
	parts [shortReadRefillAttempts + 3]deliveryPart
	count int
}

func (part deliveryPart) stage(ctx context.Context) {
	d, _ := ctx.Value(deliveryKey{}).(*deliveryRequest)
	if d == nil || part.n <= 0 || d.count == len(d.parts) {
		return
	}
	if part.src > srcFetchBlock {
		part.src = srcUnknown
	}
	d.parts[d.count] = part
	d.count++
}

func (d *deliveryRequest) commit(size int) {
	for _, part := range d.parts[:d.count] {
		n := min(size, part.n)
		deliveredTorrent[part.src].Add(int64(n))
		if part.session != nil {
			part.session.delivered[part.src].Add(int64(n))
			if n > 0 {
				part.session.notePlayDelivery(d, part.src, int64(n))
			}
		}
		size -= n
	}
	// A successful return without a matching TTFF observation still counts.
	if size > 0 {
		deliveredTorrent[srcUnknown].Add(int64(size))
	}
}
