package retention

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"

	"flodni/internal/usenet"

	"golang.org/x/sys/unix"
)

// A hold is self-describing even if power fails between a rename and
// publication of the final ledger. Empty directories are harmless remnants
// of interrupted moves or successful restores. Never purge these entries.
type hold struct {
	Name string
	File stamp
}

func inspectHold(state *os.File, name string) (string, stamp, error) {
	id, digest, ok := strings.Cut(name, ".")
	if !ok || !validID(id) || !validID(digest) {
		return "", stamp{}, errUnsafe
	}
	d, err := subdir(state, name, false)
	if err != nil {
		return "", stamp{}, errUnsafe
	}
	defer func() { _ = d.Close() }()
	names, err := d.ReadDir(2)
	if errors.Is(err, io.EOF) && len(names) == 0 {
		return "", stamp{}, nil
	}
	if err != nil {
		return "", stamp{}, errUnsafe
	}
	if len(names) != 1 || names[0].Name() != id+".json" {
		return "", stamp{}, errUnsafe
	}
	_, s, err := readFile(d, id+".json", usenet.MaxNZBBytes)
	if err != nil || s.Digest != digest {
		return "", stamp{}, errUnsafe
	}
	return id, s, nil
}

func holds(ctx context.Context, state *os.File, r *Report) (map[string]hold, int, error) {
	held := map[string]hold{}
	remaining := maxCatalogEntries
	if state == nil {
		return held, remaining, nil
	}
	err := eachName(ctx, state, &remaining, func(name string) error {
		if name == stateFile || name == reportFile || interruptedWrite(state, name) {
			return nil
		}
		id, s, err := inspectHold(state, name)
		if err != nil {
			return err
		}
		if id != "" {
			if _, duplicate := held[id]; duplicate {
				return errUnsafe
			}
			held[id] = hold{name, s}
			r.Quarantined = r.Quarantined.plus(s.total())
		}
		return nil
	})
	return held, remaining, err
}

func canRestore(activeCount int, activeBytes, heldBytes, quota int64) bool {
	return activeCount < maxCatalogEntries && heldBytes > 0 && heldBytes <= quota-activeBytes
}

func restoreRelease(ctx context.Context, d *os.File, quota int64, key []byte, id string, h hold) (*usenet.Release, error) {
	if h.Name == "" {
		return nil, errUnsafe
	}
	sub, err := subdir(d, h.Name, false)
	if err != nil {
		return nil, errUnsafe
	}
	defer func() { _ = sub.Close() }()
	entries, lib, err := loadCatalog(ctx, sub, quota, key)
	if err != nil || len(entries) != 1 || entries[id] != h.File {
		return nil, errUnsafe
	}
	return lib.Get(id), nil
}

func move(catalog, state *os.File, id string, s stamp, restore bool) error {
	if !current(nil, catalog) || !current(catalog, state) || !privateDir(catalog, os.Geteuid()) || !privateDir(state, os.Geteuid()) {
		return errUnsafe
	}
	held, err := subdir(state, id+"."+s.Digest, !restore)
	if err != nil {
		return errUnsafe
	}
	defer func() { _ = held.Close() }()
	from, to := catalog, held
	if restore {
		from, to = to, from
	}
	name := id + ".json"
	_, actual, err := readFile(from, name, usenet.MaxNZBBytes)
	if err != nil || actual != s || !current(state, held) {
		return errUnsafe
	}
	if unix.Renameat2(int(from.Fd()), name, int(to.Fd()), name, unix.RENAME_NOREPLACE) != nil {
		return errUnsafe
	}
	// Sync the new name before the old directory. Report a failed pass on
	// either sync error. The next inventory reads both sides of the move.
	if to.Sync() != nil || from.Sync() != nil {
		return errUnsafe
	}
	_, saved, err := readFile(to, name, usenet.MaxNZBBytes)
	if err != nil || saved.ID != s.ID || saved.Digest != s.Digest {
		return errUnsafe
	}
	return nil
}
