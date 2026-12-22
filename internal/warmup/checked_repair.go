package warmup

import (
	"bytes"
	"context"
	"os"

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
		if d.writeGeneration() != r.gen || !r.writeRepair(ctx, p) {
			d.checked.unpersisted.Add(1)
		}
	}
	return r.current()
}

// Under tailMu, overwrite just the occupied block. Never create a window,
// extend it, fill an unproven hole, change coverage or evict another file.
func (r *checkedRequest) writeRepair(ctx context.Context, p checkedPart) bool {
	d, w := r.d, p.window
	tail := w.tr != nil
	now, err := d.checkWindow(r.key, r.size, tail)
	if err != nil || !bytes.Equal(now.header, w.header) || !p.occupied(r.size) {
		return false
	}
	rel := p.base - w.start
	f, err := d.openCacheFile(w.path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || fi.Mode().Perm()&0222 == 0 || !sameCheckedVersion(w.file, fi) {
		return false
	}
	// A damaged sparse extent could otherwise grow while the quota is full.
	hole, err := unix.Seek(int(f.Fd()), rel, unix.SEEK_HOLE)
	if err != nil || hole < rel+p.length {
		return false
	}
	proof, err := d.statCacheFile(w.path + checksSuffix)
	if err == nil {
		if p.proof == nil || !sameCheckedVersion(p.proof, proof) {
			return false
		}
	} else if !os.IsNotExist(err) || p.proof != nil {
		return false
	}
	d.credit(w.path, allocatedBytes(fi))
	need := checksFootprint(w.length)
	if d.QuotaBytes()-d.TrackedBytes() < need {
		return false
	}
	finish, ok := d.allocation.reserve(p.length+tailPage+need+allocationMetadata, true)
	if !ok {
		return false
	}
	settled := true
	defer func() { finish(settled) }()
	if !d.currentWindow(w.path, fi) || ctx.Err() != nil {
		return false
	}
	settled = false
	delete(d.fragments, w.path)
	if _, err = f.WriteAt(p.data, rel); err == nil && ctx.Err() == nil {
		settled = d.sealWindowWithPermit(ctx, r.key, r.size, tail, f, rel, p.data, true) == nil
	}
	if updated, e := f.Stat(); e == nil && d.currentWindow(w.path, updated) {
		d.credit(w.path, allocatedBytes(updated))
		w.file = updated
	}
	return settled
}
