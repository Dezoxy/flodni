package daemon

import (
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"flodni/internal/cache"
	"flodni/internal/lockmgr"
	"flodni/internal/vfs"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestShortEpisodeStartupAndMountedLookupUseTheSamePolicy(t *testing.T) {
	useTestGlobals(t)
	b, _ := pruneEnv(t)
	cfg := *gc()
	cfg.PhysicalSourcePath = b.sourcePath
	globalConfig.Store(&cfg)
	previousCache, previousLocks := metaCache, globalLockManager
	metaCache, globalLockManager = cache.NewLRUCache(1<<20, time.Minute), lockmgr.NewLockManager(time.Hour)
	t.Cleanup(func() { metaCache, globalLockManager = previousCache, previousLocks })

	const name = "Example_Show_S08E01_aaaaaaaa.mkv"
	dir := filepath.Join("Example_Show (2001)", "Season.08")
	episode := filepath.Join(b.sourcePath, "tv", dir, name)
	movie := filepath.Join(b.sourcePath, "movies", dir, name)
	writeStub(t, episode, inLibHash, vfs.MinEpisodeFileSize)
	writeStub(t, movie, inLibHash, vfs.MinEpisodeFileSize)
	b.processFile(episode)
	b.processFile(movie)
	if meta, ok := b.metaCache.Get(episode); !ok || meta.Size != vfs.MinEpisodeFileSize {
		t.Fatalf("startup episode metadata = %+v, present=%v", meta, ok)
	}
	if _, ok := b.metaCache.Get(movie); ok || b.invalidStubs != 1 {
		t.Fatalf("startup movie present=%v, invalid stubs=%d, want (false, 1)", ok, b.invalidStubs)
	}

	tvDir := &VirtualDirNode{physicalPath: filepath.Dir(episode)}
	fs.NewNodeFS(tvDir, &fs.Options{})
	var out fuse.EntryOut
	node, errno := tvDir.Lookup(t.Context(), name, &out)
	if errno != 0 || node == nil || out.Size != vfs.MinEpisodeFileSize {
		t.Fatalf("TV lookup node=%v size=%d errno=%v", node, out.Size, errno)
	}
	if _, ok := node.Operations().(*VirtualMkvNode); !ok {
		t.Fatalf("TV lookup returned %T, want a virtual movie node", node.Operations())
	}
	if !((coldStub{path: episode, url: "http://engine/stream?link=" + inLibHash + "&index=1&play", size: vfs.MinEpisodeFileSize}).stillCurrent()) {
		t.Fatal("cold stub recheck refused the same short episode")
	}

	movieDir := &VirtualDirNode{physicalPath: filepath.Dir(movie)}
	fs.NewNodeFS(movieDir, &fs.Options{})
	if _, errno := movieDir.Lookup(t.Context(), name, &fuse.EntryOut{}); errno != syscall.ENOENT {
		t.Fatalf("movie lookup errno=%v, want ENOENT", errno)
	}
}
