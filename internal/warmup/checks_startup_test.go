package warmup

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestChecksStartupEnumerationFailure(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run([]string{"marker", "scan"}[failAt-1], func(t *testing.T) {
			oldDisk, oldQuota, oldStart := DiskWarmup, diskQuotaGB, startInfo.Load()
			oldHead, oldTail, oldBoundary, oldPersist := FileSize, TailWarmupSize, headBoundaryChunk, persistTails
			defer func() {
				DiskWarmup, diskQuotaGB = oldDisk, oldQuota
				startInfo.Store(oldStart)
				FileSize, TailWarmupSize, headBoundaryChunk, persistTails = oldHead, oldTail, oldBoundary, oldPersist
				listStartupDir = readCacheDir
			}()
			var borrowed *os.Root
			calls := 0
			listStartupDir = func(root *os.Root) ([]os.DirEntry, error) {
				borrowed = root
				calls++
				if calls == failAt {
					return nil, errors.New("synthetic read failure")
				}
				return readCacheDir(root)
			}
			logs := captureLog(t)
			DiskWarmup = &DiskWarmupCache{verifyBlocks: true}
			InitDiskWarmup(Options{Dir: t.TempDir(), VerifyBlocks: true})
			if DiskWarmup != nil || Started().Active || calls != failAt {
				t.Fatal("strict startup accepted failed index enumeration")
			}
			if _, err := borrowed.Stat("."); err == nil {
				t.Fatal("cache retained the owned root")
			}
			if got := logs.String(); !strings.Contains(got, "cannot enumerate verified index") || strings.Contains(got, "synthetic read failure") {
				t.Fatal("missing or unredacted refusal")
			}
		})
	}
}
