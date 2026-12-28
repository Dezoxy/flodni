package warmup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Bound full-block allocations even while daemon admission is busy.
// Healthy disk hits do not need a repair slot.
var checkedRepairs = make(chan struct{}, 16)

func (r *checkedRequest) repairPart(ctx context.Context, p *checkedPart, repair func(context.Context, int64, []byte) error) error {
	if repair == nil {
		return errInvalidChecks
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case checkedRepairs <- struct{}{}:
	}
	defer func() { <-checkedRepairs }()
	if err := ctx.Err(); err != nil {
		return err
	}
	p.data = make([]byte, p.length)
	if err := repair(ctx, p.base, p.data); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Do not retain the callback's scratch for a delayed disk write or a
	// retry. The checked worker never receives the caller's destination.
	if !p.occupied(r.size) {
		return checkedIO(ctx, r.current)
	}
	p.data = bytes.Clone(p.data)
	return checkedIO(ctx, func() error { return r.persist(ctx, *p) })
}

// The repair callback has already returned a verified block. A stale
// request must fail, but inability to cache that block is not a read error.
func (r *checkedRequest) persist(ctx context.Context, p checkedPart) error {
	d := r.d
	if p.occupied(r.size) {
		d.tailMu.Lock()
		defer d.tailMu.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := r.current(); err != nil {
			return err
		}
		if reason := r.writeRepair(ctx, p); reason != repairOK {
			d.checked.failures[reason].Add(1)
			d.checked.unpersisted.Add(1)
		}
	}
	return r.current()
}

type repairReason uint8

const (
	repairOK repairReason = iota
	repairWrite
	repairProof
	repairIdentity
	repairCapacity
	repairUnavailable
	repairCancelled
	repairReasonCount
)

// RepairStats counts final unsaved occupied blocks by reason, and extra
// write attempts separately. A skipped retry never issued a second write.
type RepairStats struct {
	Write, Proof, Identity, Capacity, Unavailable, Cancelled uint64
	Attempts, Saved, Failed, Skipped                         uint64
}

func (d *DiskWarmupCache) RepairStats() RepairStats {
	if d == nil {
		return RepairStats{}
	}
	c := &d.checked
	return RepairStats{
		Write: c.failures[repairWrite].Load(), Proof: c.failures[repairProof].Load(),
		Identity: c.failures[repairIdentity].Load(), Capacity: c.failures[repairCapacity].Load(),
		Unavailable: c.failures[repairUnavailable].Load(), Cancelled: c.failures[repairCancelled].Load(),
		Attempts: c.attempts.Load(), Saved: c.saved.Load(), Failed: c.failed.Load(), Skipped: c.skipped.Load(),
	}
}

func (p checkedPart) sameProof(d *DiskWarmupCache) bool {
	proof, err := d.statCacheFile(p.window.path + checksSuffix)
	if err != nil {
		return os.IsNotExist(err) && p.proof == nil
	}
	return p.proof != nil && sameCheckedVersion(p.proof, proof)
}

// Validate the original pins again before a retry. A failed syscall cannot
// supply a new file version, proof or coverage for its successor.
func (r *checkedRequest) repairTarget(p checkedPart, f *os.File) repairReason {
	d, w := r.d, p.window
	now, err := d.checkWindow(r.key, r.size, w.tr != nil)
	if err != nil || d.writeGeneration() != r.gen || !bytes.Equal(now.header, w.header) || !p.occupied(r.size) {
		return repairIdentity
	}
	fi, err := f.Stat()
	if err != nil || fi.Mode().Perm()&0222 == 0 {
		return repairUnavailable
	}
	if !sameCheckedVersion(w.file, fi) {
		return repairIdentity
	}
	// A damaged sparse extent could otherwise grow while the quota is full.
	rel := p.base - w.start
	hole, err := unix.Seek(int(f.Fd()), rel, unix.SEEK_HOLE)
	if err != nil || hole < rel+p.length {
		return repairUnavailable
	}
	if !p.sameProof(d) {
		return repairProof
	}
	if !d.currentWindow(w.path, fi) {
		return repairIdentity
	}
	d.credit(w.path, allocatedBytes(fi))
	if d.QuotaBytes()-d.TrackedBytes() < checksFootprint(w.length) {
		return repairCapacity
	}
	return repairOK
}

func repairError(ctx context.Context, err error, fallback repairReason) repairReason {
	switch {
	case ctx.Err() != nil:
		return repairCancelled
	case errors.Is(err, ErrNoRoom), errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		return repairCapacity
	case errors.Is(err, os.ErrPermission), errors.Is(err, unix.EROFS):
		return repairUnavailable
	}
	return fallback
}

// Under tailMu, overwrite just the occupied block. Never create a window,
// extend it, fill an unproven hole, change coverage or evict another file.
func (r *checkedRequest) writeRepair(ctx context.Context, p checkedPart) (result repairReason) {
	d, w := r.d, p.window
	if d.writeGeneration() != r.gen {
		return repairIdentity
	}
	f, err := d.openCacheFile(w.path, os.O_RDWR, 0)
	if err != nil {
		return repairError(ctx, err, repairUnavailable)
	}
	defer func() { _ = f.Close() }()
	if reason := r.repairTarget(p, f); reason != repairOK {
		return reason
	}
	finish, ok := d.allocation.reserve(p.length+tailPage+checksFootprint(w.length)+allocationMetadata, true)
	if !ok {
		return repairCapacity
	}
	settled := true
	defer func() { finish(settled) }()
	// A guarded mount sample can block. Do not write through an old
	// descriptor or replace a proof that changed during admission.
	if d.allocation != nil {
		if reason := r.repairTarget(p, f); reason != repairOK {
			return reason
		}
	}
	if ctx.Err() != nil {
		return repairCancelled
	}
	settled = false
	delete(d.fragments, w.path)
	rel := p.base - w.start
	writeAt := d.checked.writeAt
	if writeAt == nil {
		writeAt = (*os.File).WriteAt
	}
	n, err := writeAt(f, p.data, rel)
	if retryableRepair(n, err) {
		attempted := false
		defer func() {
			if !attempted {
				d.checked.skipped.Add(1)
			} else if result == repairOK {
				d.checked.saved.Add(1)
			} else {
				d.checked.failed.Add(1)
			}
		}()
		now := time.Now()
		if !repairTimeLeft(ctx, now) || !repairRetries.try(now) {
			return repairError(ctx, err, repairWrite)
		}
		defer func() { repairRetries.finish(time.Now()) }()
		// The zero-byte attempt staged no proof. Keep its full peak
		// reservation for the same extent, and recheck physical headroom.
		if !d.allocation.canFitMedia(0) {
			return repairCapacity
		}
		if r.current() != nil {
			return repairIdentity
		}
		if reason := r.repairTarget(p, f); reason != repairOK {
			return reason
		}
		if !repairTimeLeft(ctx, time.Now()) {
			return repairError(ctx, err, repairWrite)
		}
		attempted = true
		d.checked.attempts.Add(1)
		n, err = writeAt(f, p.data, rel)
	}
	switch {
	case err != nil || n != len(p.data) || ctx.Err() != nil:
		result = repairError(ctx, err, repairWrite)
	case !p.sameProof(d):
		result = repairProof
	default:
		if err = d.sealWindowWithPermit(ctx, r.key, r.size, w.tr != nil, f, rel, p.data, true); err != nil {
			result = repairError(ctx, err, repairProof)
		}
	}
	settled = result == repairOK
	if updated, e := f.Stat(); e == nil && d.currentWindow(w.path, updated) {
		d.credit(w.path, allocatedBytes(updated))
		w.file = updated
	}
	return result
}
