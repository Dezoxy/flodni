package warmup

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestRepairRetryEligible(t *testing.T) {
	for _, err := range []error{syscall.EIO, syscall.EINTR, syscall.EAGAIN, syscall.ETIMEDOUT} {
		wrapped := &os.PathError{Op: "write", Err: err}
		if !retryableRepair(0, wrapped) || retryableRepair(1, wrapped) {
			t.Errorf("wrong retry decision for %v", err)
		}
	}
	for _, err := range []error{nil, errors.New("other"), syscall.ENOSPC, syscall.EDQUOT, syscall.EROFS, context.Canceled, context.DeadlineExceeded} {
		if retryableRepair(0, err) {
			t.Errorf("retried %v", err)
		}
	}
}

func TestRepairRetryBudget(t *testing.T) {
	var b repairRetryBudget
	now := time.Now()
	if !b.try(now) {
		t.Fatal("initial repair denied")
	}
	if b.try(now.Add(time.Hour)) {
		t.Fatal("overlapping retries admitted")
	}
	b.finish(now)
	if b.try(now.Add(time.Second - time.Nanosecond)) {
		t.Fatal("backoff ignored")
	}
	if !b.try(now.Add(time.Second)) {
		t.Fatal("retry never re-enabled")
	}
	b.finish(now.Add(time.Second))
}

func TestRepairRetryDeadline(t *testing.T) {
	now := time.Now()
	ctx, cancel := context.WithDeadline(t.Context(), now.Add(time.Second))
	defer cancel()
	if !repairTimeLeft(ctx, now) || repairTimeLeft(ctx, now.Add(time.Nanosecond)) || !repairTimeLeft(t.Context(), now) {
		t.Fatal("one-second retry margin ignored")
	}
	cancel()
	if repairTimeLeft(ctx, now) {
		t.Fatal("cancelled retry admitted")
	}
}
