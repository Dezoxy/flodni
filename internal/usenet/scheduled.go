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
	if r == nil {
		return os.ErrNotExist
	}
	defer l.HoldWindowWarmup()()
	files, err := l.reopen(ctx, r, nil)
	if err != nil {
		return err
	}
	err = l.checkAvailable(ctx, files)
	if _, check := l.reopen(ctx, r, files); check != nil {
		return check
	}
	return err
}
