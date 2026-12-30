package retention

import (
	"context"
	"errors"
	"maps"
	"os"
	"reflect"
)

// Rebinding is only for a restored, previously initialized catalog. Neither
// a missing ledger nor a failed first inventory proves a previous binding.
func (l ledger) bound(prefix string) bool {
	if l.Catalog.Inode == 0 || l.Prefix != prefix || l.Last <= 0 || l.Day <= 0 || l.Baseline <= 0 || !distinctRoots(l.Catalog, l.Roots) {
		return false
	}
	for _, root := range l.Roots {
		if root.Inode == 0 {
			return false
		}
	}
	return true
}

// Inspect all roots even if one cannot be opened. Another root may
// already prove a changed binding that invalidates a prior success report.
func probeBinding(o Options, prior ledger, catalog identity) ([3]identity, bool, error) {
	var ids [3]identity
	changed := catalog != prior.Catalog
	var failed error
	for i, path := range []string{o.Library, o.Staging, o.Bridge} {
		d, err := openDirectory(nil, path)
		if err != nil {
			failed = errUnsafe
			continue
		}
		ids[i], err = fileID(d)
		if d.Close() != nil || err != nil {
			failed = errUnsafe
			continue
		}
		changed = changed || ids[i] != prior.Roots[i]
	}
	return ids, changed, failed
}

// Compare the full serialized identities without retaining two decoded
// libraries. This includes every held envelope, even unreferenced ones.
func sameFiles(ctx context.Context, catalog, state *os.File, active map[string]stamp, held map[string]hold) bool {
	again, _, err := activeFiles(ctx, catalog)
	if err != nil || !maps.Equal(active, again) {
		return false
	}
	saved, _, err := holds(ctx, state, &Report{})
	return err == nil && maps.Equal(held, saved)
}

func publishBinding(ctx context.Context, catalog, state *os.File, prior ledger, refs references, entries map[string]stamp, r *Report) error {
	for id, file := range entries {
		r.Active = r.Active.plus(file.total())
		if refs.IDs[id] {
			r.Referenced = r.Referenced.plus(file.total())
		} else {
			r.Unlinked = r.Unlinked.plus(file.total())
		}
	}
	next := prior.invalidated()
	var err error
	next.Catalog, err = fileID(catalog)
	if err != nil {
		return err
	}
	next.Roots = refs.Roots
	next.Baseline = max(prior.Baseline, refs.LibraryCount)
	next.Last = max(prior.Last, r.AsOf.UnixNano())
	saved, err := readLedger(state)
	if err != nil || !reflect.DeepEqual(saved, prior) {
		return errUnsafe
	}
	ready := func() bool {
		return ctx.Err() == nil && current(nil, catalog) && current(catalog, state) && privateDir(catalog, os.Geteuid()) && privateDir(state, os.Geteuid())
	}
	r.Status = "ok"
	if !r.Valid() || !ready() {
		return errUnsafe
	}
	// Publish only after both complete inventories. If the atomic rename
	// succeeds but its directory sync or the report fails, put the original
	// ledger back through the pinned state directory before returning failure.
	if writeJSON(state, stateFile, next.record()) != nil || !ready() || publishReport(state, *r) != nil {
		return errors.Join(errUnsafe, writeJSON(state, stateFile, prior.record()))
	}
	return nil
}
