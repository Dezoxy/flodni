package ratelimit

import (
	"testing"
	"time"
)

func TestTryAcquireSharesDemandTokensWithoutWaiting(t *testing.T) {
	empty := NewRateLimiter(0, time.Hour)
	defer empty.Stop()
	if empty.TryAcquire() {
		t.Fatal("zero-capacity bucket granted a token")
	}
	rl := NewRateLimiter(2, time.Hour)
	defer rl.Stop()
	if !rl.TryAcquire() || rl.Acquire(t.Context()) != nil || rl.TryAcquire() {
		t.Fatal("expected exactly two shared tokens")
	}
	rl.reset()
	rl.Stop()
	if !rl.TryAcquire() || !rl.TryAcquire() || rl.TryAcquire() {
		t.Fatal("stop should leave existing tokens like Acquire")
	}
	rl.reset()
	if rl.TryAcquire() {
		t.Fatal("stopped bucket refilled")
	}
}
