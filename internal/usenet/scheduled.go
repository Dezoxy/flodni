package usenet

import (
	"context"
	"os"
)

// RecheckScheduled uses the same STAT sweep as a manual recheck. Verify
// the pinned selection on both sides so a stale catalog cannot earn a
// result for a file removed or replaced outside the daemon.
func (l *Library) RecheckScheduled(ctx context.Context, id string) error {
	r := l.Get(id)
	if r == nil || !l.currentSelection(r) {
		return os.ErrNotExist
	}
	defer l.HoldWindowWarmup()()
	err := l.checkAvailable(ctx, r.Files)
	if !l.currentSelection(r) {
		return os.ErrNotExist
	}
	return err
}

func (l *Library) currentSelection(r *Release) bool {
	root, err := os.OpenRoot(l.dir)
	if err != nil {
		return false
	}
	defer func() { _ = root.Close() }()
	d, err := root.Stat(".")
	if err != nil || !os.SameFile(d, l.dirInfo) || d.Mode().Perm()&0022 != 0 {
		return false
	}
	name := r.ID + ".json"
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > MaxNZBBytes {
		return false
	}
	files, err := readManifest(root, name, r.ID, info, l.archiveSeal)
	// Every file's window keys include the entire persisted envelope digest,
	// even for sealed releases whose ID describes only the layout.
	return err == nil && len(files) > 0 && len(files) == len(r.Files) && files[0].windowKeys == r.Files[0].windowKeys && l.Get(r.ID) == r
}
