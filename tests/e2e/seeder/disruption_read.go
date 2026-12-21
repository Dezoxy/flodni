package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
)

const mixedScanReads = (1 << 20) / capacityChunk

func mixedCase(mode string) bool {
	return mode == "mixed-baseline" || mode == "mixed-slow" || mode == "mixed-cut"
}

func interruptedCase(mode string) bool {
	return mode == "outage" || mode == "mixed-slow" || mode == "mixed-cut"
}

// Keep D's 48 prefix and 143 resumed digests in their ordinary order. The
// Matroska header replaces only the start of the first pseudorandom block.
func mixedSeekDigests() [][sha256.Size]byte {
	expected := capacityDigests(3, 0, capacityReads-1, true)
	first := make([]byte, capacityChunk)
	_, _ = rand.NewChaCha8([32]byte{capacitySeed + 3}).Read(first)
	copy(first, mixedHeader())
	expected[0] = sha256.Sum256(first)
	return slices.Insert(expected, capacityPrefix, sha256.Sum256(mixedTail()))
}

func (r *capacityReader) readOffset(i int) int64 {
	if !r.seek || i < capacityPrefix {
		return r.offset + int64(i*capacityChunk)
	}
	index := i - capacityPrefix
	if r.tail {
		if index == 0 {
			return capacitySize - capacityChunk
		}
		index--
	}
	return capacitySeek + int64(index*capacityChunk)
}

// A separate handle with its own timestamps and no pacing. Share only A's
// pinned identity and immutable digests with the timed viewer.
func (r *capacityReader) readPrefix(ctx context.Context, root *os.Root, count int) (capacitySpan, error) {
	prefix := capacityReader{
		name: r.name, info: r.info,
		expected: r.expected[:count], reads: make([]capacitySpan, count),
	}
	if err := prefix.read(ctx, root, "", capacityPhases{}); err != nil {
		return capacitySpan{}, err
	}
	return capacitySpan{prefix.open, prefix.reads[count-1].end}, nil
}

func (report *capacityReport) mixedStarts(ctx context.Context, root *os.Root, a *capacityReader) error {
	cold, err := a.readPrefix(ctx, root, 1)
	if err != nil {
		return fmt.Errorf("cold read: %w", err)
	}
	reopen, err := a.readPrefix(ctx, root, 1)
	if err != nil {
		return fmt.Errorf("reopen read: %w", err)
	}
	report.ColdMS = new(milliseconds(cold.end.Sub(cold.start)))
	report.ReopenMS = new(milliseconds(reopen.end.Sub(reopen.start)))
	return nil
}

func (report *capacityReport) recordScan(scan capacitySpan, readers []capacityReader) error {
	for _, viewer := range readers {
		if scan.start.Before(viewer.reads[0].end) || scan.end.After(viewer.reads[len(viewer.reads)-1].end) {
			return errors.New("background scan outside viewer window")
		}
	}
	report.ScanBytes = mixedScanReads * capacityChunk
	return nil
}
