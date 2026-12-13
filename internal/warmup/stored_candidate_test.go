package warmup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const candidateHash = "0000000000000000000000000000000000000001"

func TestReadStoredCandidateUsesExactHeadAndTailCoverage(t *testing.T) {
	previous := evictByRead.Load()
	SetEvictionOrder(EvictOrderRead)
	t.Cleanup(func() { evictByRead.Store(previous) })
	disk := &DiskWarmupCache{dir: t.TempDir()}
	key := FileKey{Hash: candidateHash, FileIdx: 1}
	const (
		block    = 4096
		fileSize = 4 * block
	)
	head, tail := disk.filePath(key.Hash, key.FileIdx), disk.tailPath(key.Hash, key.FileIdx)
	if err := os.WriteFile(head, bytes.Repeat([]byte{0x81}, 2*block), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tail, bytes.Repeat([]byte{0x42}, 3*block), 0600); err != nil {
		t.Fatal(err)
	}
	coverage := &tailRange{start: block, window: 3 * block, size: fileSize}
	coverage.add(block, 2*block)
	disk.tailCoverage.Store(tail, coverage)
	stamp := new(atomic.Int64)
	stamp.Store(123)
	disk.lastRead.Store(key, stamp)

	dst := make([]byte, block)
	n, err := disk.ReadStoredCandidate(t.Context(), key.Hash, key.FileIdx, fileSize, block+block/2, dst)
	if n != len(dst) || err != nil || !bytes.Equal(dst, append(bytes.Repeat([]byte{0x81}, block/2), bytes.Repeat([]byte{0x42}, block/2)...)) {
		t.Fatalf("covered head and tail read: n=%d err=%v first=%x last=%x", n, err, dst[0], dst[len(dst)-1])
	}
	if stamp.Load() != 123 {
		t.Fatal("candidate metadata read changed eviction age")
	}
	if _, ok := disk.handles.Load(head); ok {
		t.Fatal("candidate metadata read created a playback handle")
	}
	for _, request := range []struct {
		size, offset int64
	}{
		{fileSize, 3 * block},         // physically present, but not covered
		{fileSize, 2*block + block/2}, // starts covered and extends into the gap
		{fileSize + block, 2 * block}, // coverage belongs to another file size
		{fileSize, -1},                // invalid range
		{fileSize, fileSize - 1},      // beyond EOF
	} {
		n, err := disk.ReadStoredCandidate(t.Context(), key.Hash, key.FileIdx, request.size, request.offset, dst)
		if n != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("invalid candidate range %+v: n=%d err=%v", request, n, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if n, err := disk.ReadStoredCandidate(ctx, key.Hash, key.FileIdx, fileSize, 0, dst); n != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled candidate: n=%d err=%v", n, err)
	}
}

func TestReadStoredCandidateRejectsHeadHolesAndSymlinks(t *testing.T) {
	const size = 2 << 20
	disk := &DiskWarmupCache{dir: t.TempDir()}
	head := disk.filePath(candidateHash, 1)
	holeyFile(t, head, size)
	dst := make([]byte, 32)
	if n, err := disk.ReadStoredCandidate(t.Context(), candidateHash, 1, size, size/2, dst); n != 0 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("sparse head candidate: n=%d err=%v", n, err)
	}
	if err := os.Remove(head); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "target")
	denseFile(t, outside, 4096)
	if err := os.Symlink(outside, head); err != nil {
		t.Fatal(err)
	}
	if n, err := disk.ReadStoredCandidate(t.Context(), candidateHash, 1, size, 0, dst); n != 0 || err == nil {
		t.Fatalf("candidate from a symlink: n=%d err=%v", n, err)
	}
	if n, err := disk.ReadStoredCandidate(t.Context(), "../"+strings.Repeat("a", 40), 1, size, 0, dst); n != 0 || err == nil {
		t.Fatalf("candidate from invalid identity: n=%d err=%v", n, err)
	}
}
