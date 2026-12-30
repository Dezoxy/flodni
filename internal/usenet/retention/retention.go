package retention

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"flodni/internal/usenet"

	"golang.org/x/sys/unix"
)

type Options struct {
	Catalog, Library, Staging, Bridge, TargetPrefix string
	QuotaBytes                                      int64
	GraceDays                                       int
	Mode, RestoreID                                 string
	BackupVerified                                  bool
	LoadKey                                         func() ([]byte, error)
}

func validID(s string) bool {
	if len(s) != 64 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func validLimits(grace int, quota int64) bool {
	return grace >= 14 && grace <= 36500 && quota > 0 && quota <= usenet.MaxCatalogQuotaBytes
}

func (o Options) Valid() bool {
	if !validLimits(o.GraceDays, o.QuotaBytes) || filepath.Dir(o.TargetPrefix) == "/" {
		return false
	}
	paths := []string{o.Catalog, o.Library, o.Staging, o.Bridge, o.TargetPrefix}
	for i, p := range paths {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || p == "/" {
			return false
		}
		for _, q := range paths[:i] {
			if strings.HasPrefix(q+"/", p+"/") || strings.HasPrefix(p+"/", q+"/") {
				return false
			}
		}
	}
	switch o.Mode {
	case "preview":
		return o.RestoreID == ""
	case "apply", "rebind":
		return o.BackupVerified && o.RestoreID == ""
	case "restore":
		return o.BackupVerified && validID(o.RestoreID)
	}
	return false
}

// Run requires cold snapshots or a stopped stack under the host writer
// lock. The directory flock additionally excludes a running Core daemon.
func Run(ctx context.Context, o Options) (Report, error) {
	return run(ctx, o, time.Now().UTC(), nil)
}

func run(ctx context.Context, o Options, now time.Time, beforeCommit func()) (Report, error) {
	r := Report{Version: 1, AsOf: now, Mode: o.Mode, Status: "failed", GraceDays: o.GraceDays, QuotaBytes: o.QuotaBytes}
	if !o.Valid() {
		return r, errUnsafe
	}
	catalog, err := lockCatalog(o.Catalog, unix.LOCK_EX)
	if err != nil {
		return r, errUnsafe
	}
	defer func() { _ = catalog.Close() }()
	if !privateDir(catalog, os.Geteuid()) {
		return r, errUnsafe
	}
	// Rebind cannot initialize or invalidate a ledger before verifying its old binding.
	mutate := o.Mode == "apply" || o.Mode == "restore"
	state, err := subdir(catalog, stateDir, mutate)
	if err != nil && (mutate || !errors.Is(err, os.ErrNotExist)) {
		return r, errUnsafe
	}
	var old Report
	if state != nil {
		defer func() { _ = state.Close() }()
		if err := readJSON(state, reportFile, 4096, &old); err != nil && !errors.Is(err, os.ErrNotExist) {
			return r, errUnsafe
		}
	}
	prior, ledgerErr := readLedger(state)
	if mutate {
		if !current(nil, catalog) || !current(catalog, state) {
			return r, errUnsafe
		}
		// Leave a damaged ledger intact for inspection. Never carry the
		// previous success report forward after a failed validation.
		if ledgerErr == nil {
			ledgerErr = writeJSON(state, stateFile, prior.invalidated().record())
		}
		if writeJSON(state, reportFile, r) != nil {
			return r, errUnsafe
		}
	}
	if ledgerErr != nil || o.Mode == "rebind" && !prior.bound(o.TargetPrefix) {
		return r, errUnsafe
	}
	if o.Mode != "rebind" && (old.Status != "ok" || !old.Valid() || old.AsOf.UnixNano() != prior.Last) {
		prior = prior.invalidated()
	}
	err = process(ctx, o, &r, catalog, state, prior, beforeCommit)
	if err != nil {
		r.Status = "failed"
		return r, errUnsafe
	}
	if !r.Valid() || mutate && (!current(nil, catalog) || !current(catalog, state) || publishReport(state, r) != nil) {
		r.Status = "failed"
		return r, errUnsafe
	}
	return r, nil
}

func process(ctx context.Context, o Options, r *Report, catalog, state *os.File, prior ledger, beforeCommit func()) error {
	catalogID, err := fileID(catalog)
	if err != nil {
		return err
	}
	var expected [3]identity
	if o.Mode == "rebind" {
		roots, changed, probeErr := probeBinding(o, prior, catalogID)
		if !changed {
			return errUnsafe
		}
		// Retire stale success before any key, manifest or journal read.
		// Neither the old ledger nor an unchanged binding is rewritten.
		if !current(nil, catalog) || !current(catalog, state) || writeJSON(state, reportFile, r) != nil || probeErr != nil {
			return errUnsafe
		}
		expected = roots
	}
	var key []byte
	if o.LoadKey != nil {
		key, err = o.LoadKey()
		defer clear(key)
		if err != nil {
			return err
		}
	}
	entries, lib, err := loadCatalog(ctx, catalog, o.QuotaBytes, key)
	if err != nil {
		return err
	}
	held, slots, err := holds(ctx, state, r)
	if err != nil {
		return err
	}
	var restore *usenet.Release
	if o.Mode == "restore" {
		h := held[o.RestoreID]
		if entries[o.RestoreID].Size != 0 || !canRestore(len(entries), lib.Status().UsedBytes, h.File.Size, o.QuotaBytes) {
			return errUnsafe
		}
		restore, err = restoreRelease(ctx, state, o.QuotaBytes, key, o.RestoreID, h)
		if err != nil || restore == nil {
			return errUnsafe
		}
	}
	find := func(id string) (*usenet.Release, bool) {
		if _, active := entries[id]; active {
			return lib.Get(id), true
		}
		if restore == nil && o.Mode != "rebind" {
			return nil, false
		}
		if restore != nil && id == restore.ID {
			return restore, true
		}
		other, err := restoreRelease(ctx, state, o.QuotaBytes, key, id, held[id])
		if err != nil {
			return nil, false
		}
		return other, false
	}
	refs, err := scanReferences(ctx, o, catalogID, find)
	if err != nil {
		return err
	}
	if o.Mode == "rebind" {
		if refs.Roots != expected {
			return errUnsafe
		}
		if refs.Busy {
			r.Status = "deferred"
			if !current(nil, catalog) || !current(catalog, state) {
				return errUnsafe
			}
			return writeJSON(state, reportFile, r)
		}
		for id, h := range held {
			if rel, err := restoreRelease(ctx, state, o.QuotaBytes, key, id, h); err != nil || rel == nil {
				return errUnsafe
			}
		}
		if beforeCommit != nil {
			beforeCommit()
		}
		if !sameFiles(ctx, catalog, state, entries, held) {
			return errUnsafe
		}
		latest, err := scanReferences(ctx, o, catalogID, find)
		if err != nil || !reflect.DeepEqual(refs, latest) {
			return errUnsafe
		}
		return publishBinding(ctx, catalog, state, prior, refs, entries, r)
	}
	if prior.Catalog != (identity{}) && (prior.Catalog != catalogID || prior.Roots != refs.Roots || prior.Prefix != o.TargetPrefix) {
		return errUnsafe
	}
	if refs.Busy {
		r.Status = "deferred"
		return nil
	}
	next, eligible, err := prior.observe(r, catalogID, refs, o, entries, held)
	if err != nil {
		return err
	}
	if !current(nil, catalog) || ctx.Err() != nil {
		return errUnsafe
	}
	if o.Mode != "preview" {
		if len(eligible) > 0 && slots == 0 {
			return errUnsafe
		}
		batch := next.reserve(eligible[:min(slots, len(eligible))])
		if len(batch) > 0 || restore != nil {
			if writeJSON(state, stateFile, next.invalidated().record()) != nil {
				return errUnsafe
			}
			if beforeCommit != nil {
				beforeCommit()
			}
			if !unchangedCatalog(ctx, catalog, entries) {
				return errUnsafe
			}
			latest, err := scanReferences(ctx, o, catalogID, find)
			if err != nil || !reflect.DeepEqual(refs, latest) {
				return errUnsafe
			}
			if err := execute(ctx, catalog, state, r, &next, batch, restore, held, refs); err != nil {
				return err
			}
		}
	}
	if next.Last == r.AsOf.UnixNano() {
		next.Samples = r.trend(next.Samples)
	}
	if o.Mode != "preview" {
		if !current(nil, catalog) || !current(catalog, state) || ctx.Err() != nil {
			return errUnsafe
		}
		if err := writeJSON(state, stateFile, next.record()); err != nil {
			return err
		}
	}
	r.Status = "ok"
	return nil
}

func execute(ctx context.Context, catalog, state *os.File, r *Report, next *ledger, batch []string, restore *usenet.Release, held map[string]hold, refs references) error {
	if restore != nil {
		id := restore.ID
		file := held[id].File
		if ctx.Err() != nil || move(catalog, state, id, file, true) != nil {
			return errUnsafe
		}
		r.Restored = file.total()
		r.Quarantined = r.Quarantined.minus(r.Restored)
		r.Active = r.Active.plus(r.Restored)
		if refs.IDs[id] {
			r.Referenced = r.Referenced.plus(r.Restored)
		} else {
			r.Unlinked = r.Unlinked.plus(r.Restored)
		}
		return nil
	}
	for _, id := range batch {
		file := next.Absent[id].File
		if ctx.Err() != nil || move(catalog, state, id, file, false) != nil {
			return errUnsafe
		}
		delete(next.Absent, id)
		amount := file.total()
		r.Moved = r.Moved.plus(amount)
		r.Quarantined = r.Quarantined.plus(amount)
		r.Active = r.Active.minus(amount)
		r.Unlinked = r.Unlinked.minus(amount)
		r.Eligible = r.Eligible.minus(amount)
	}
	return nil
}
