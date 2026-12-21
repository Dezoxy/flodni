package daemon

import (
	"context"
	"math"

	"flodni/internal/apiauth"
	"flodni/internal/library"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

func newFileActionHooks(probe func(context.Context, library.Item) library.ProbeResult) library.FileActionHooks {
	return library.FileActionHooks{
		RepairProbe: probe,
		ScopedAuth:  func() bool { return app.auth.Mode() == apiauth.ModeScoped },
		Open: func(hash string, index int) bool {
			return isFileOpen(warmup.FileKey{Hash: hash, FileIdx: index})
		},
		Invalidate: func(path string) {
			// A repaired stub retains its path and registry membership.
			raCache.Drop(path, 0, math.MaxInt64)
			if metaCache != nil {
				metaCache.Delete(path)
			}
		},
		Retry: func(hash string, index int, size int64, execute bool) string {
			key := warmup.FileKey{Hash: hash, FileIdx: index}
			if isFileOpen(key) {
				return "file_open"
			}
			for _, file := range storedFileList(hash) {
				if file.Index == index && file.Length == size {
					return addWarmer.RetryFile(hash, warmer.File{Index: index, Size: size}, execute)
				}
			}
			return "stored_index_unverified"
		},
		Evict: func(hash string, index int, execute bool) (int64, string) {
			key := warmup.FileKey{Hash: hash, FileIdx: index}
			if execute {
				return warmup.DiskWarmup.EvictFile(key, addWarmer.FileProtected)
			}
			return warmup.DiskWarmup.InspectFileEviction(key, addWarmer.FileProtected)
		},
	}
}
