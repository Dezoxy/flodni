package warmup

import (
	"context"
	"errors"
	"sync"
	"syscall"
	"time"
)

// Retry only a transient failure before any bytes changed. Never replay a
// partial write, a sync or a proof publication with an uncertain result.
func retryableRepair(n int, err error) bool {
	return n == 0 && (errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.EIO) || errors.Is(err, syscall.ETIMEDOUT))
}

func repairTimeLeft(ctx context.Context, now time.Time) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || deadline.Sub(now) >= time.Second)
}

// One extra operation process-wide. The permit stays occupied through
// sealing, even when the caller has already returned on its deadline.
var repairRetries repairRetryBudget

type repairRetryBudget struct {
	mu   sync.Mutex
	next time.Time
}

func (b *repairRetryBudget) try(now time.Time) bool {
	if !b.mu.TryLock() {
		return false
	}
	if now.Before(b.next) {
		b.mu.Unlock()
		return false
	}
	return true
}

func (b *repairRetryBudget) finish(now time.Time) {
	b.next = now.Add(time.Second)
	b.mu.Unlock()
}
