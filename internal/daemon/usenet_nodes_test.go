package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"flodni/internal/cache"
	"flodni/internal/usenet"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

const mountNZB = `<nzb><file subject="clip.mkv"><segments>
	<segment bytes="16" number="1">a@example.invalid</segment>
	<segment bytes="16" number="2">b@example.invalid</segment>
</segments></file></nzb>`

func usenetEntries(t *testing.T, dir fs.NodeReaddirer) []fuse.DirEntry {
	t.Helper()
	stream, errno := dir.Readdir(t.Context())
	if errno != 0 {
		t.Fatal(errno)
	}
	defer stream.Close()
	var entries []fuse.DirEntry
	for stream.HasNext() {
		entry, errno := stream.Next()
		if errno != 0 || entry.Off != uint64(len(entries)+1) {
			t.Fatalf("entry %+v errno=%v", entry, errno)
		}
		entries = append(entries, entry)
	}
	return entries
}

func TestUsenetRootOptIn(t *testing.T) {
	useTestGlobals(t)
	withDirCache(t)
	root := &VirtualMkvRoot{sourcePath: t.TempDir()}
	fs.NewNodeFS(root, &fs.Options{})
	if _, errno := root.Lookup(t.Context(), "usenet", &fuse.EntryOut{}); errno != syscall.ENOENT {
		t.Fatalf("disabled lookup: %v", errno)
	}
	if err := os.Mkdir(filepath.Join(root.sourcePath, "usenet"), 0755); err != nil {
		t.Fatal(err)
	}
	entries := usenetEntries(t, root)
	if len(entries) != 1 || entries[0].Name != "usenet" {
		t.Fatalf("physical listing %v", entries)
	}
	child, errno := root.Lookup(t.Context(), "usenet", &fuse.EntryOut{})
	if errno != 0 {
		t.Fatal(errno)
	}
	if _, ok := child.Operations().(*VirtualDirNode); !ok {
		t.Fatal("disabled mount shadowed physical directory")
	}
}

type mountArticles struct {
	fail       bool
	calls      int
	prefetched []string
}

func (a *mountArticles) PrefetchContext(ctx context.Context, id string) {
	if ctx.Err() == nil {
		a.prefetched = append(a.prefetched, id)
	}
}

func (a *mountArticles) Fetch(ctx context.Context, id string) (usenet.Article, error) {
	a.calls++
	if err := ctx.Err(); err != nil {
		return usenet.Article{}, err
	}
	if a.fail {
		return usenet.Article{}, errors.New("unavailable")
	}
	switch id {
	case "a@example.invalid":
		return usenet.Article{Data: []byte("\x1a\x45\xdf\xa3"), Size: 8, Part: 1, Total: 2}, nil
	case "b@example.invalid":
		return usenet.Article{Data: []byte("data"), Size: 8, Begin: 4, Part: 2, Total: 2}, nil
	}
	return usenet.Article{}, errors.New("unexpected article")
}

func TestUsenetReadOnlyMount(t *testing.T) {
	newTestApp(t)
	useFreshReadPath(t) // A read must work without the torrent engine.
	withDirCache(t)
	source := &mountArticles{}
	lib, err := usenet.Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	root := &VirtualMkvRoot{sourcePath: t.TempDir(), usenet: lib}
	fs.NewNodeFS(root, &fs.Options{})
	ctx := t.Context()
	for _, name := range []string{"movies", "usenet", "videos"} {
		// A physical collision after startup must never replace a synthetic node.
		if err := os.Mkdir(filepath.Join(root.sourcePath, name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	entries := usenetEntries(t, root)
	cached := usenetEntries(t, root)
	if len(entries) != 3 || len(cached) != 3 || entries[0].Name != "movies" ||
		entries[1].Name != "videos" || entries[2].Name != "usenet" || cached[2].Ino != entries[2].Ino {
		t.Fatalf("root listing %v cached %v", entries, cached)
	}
	if _, errno := root.Lookup(ctx, "movies", &fuse.EntryOut{}); errno != 0 {
		t.Fatalf("ordinary directory lookup: %v", errno)
	}

	seen := map[uint64]bool{}
	lookup := func(dir fs.NodeLookuper, entry fuse.DirEntry, mode uint32) fs.InodeEmbedder {
		t.Helper()
		var out fuse.EntryOut
		child, errno := dir.Lookup(ctx, entry.Name, &out)
		if errno != 0 || out.Ino != entry.Ino || seen[out.Ino] || out.Ino < 2 || out.Mode != mode {
			t.Fatalf("lookup %+v: %v attr %+v", entry, errno, out.Attr)
		}
		seen[out.Ino] = true
		node := child.Operations()
		var attr fuse.AttrOut
		if errno := node.(fs.NodeGetattrer).Getattr(ctx, nil, &attr); errno != 0 || attr.Attr != out.Attr {
			t.Fatalf("getattr %v: %+v vs %+v", errno, attr.Attr, out.Attr)
		}
		return node
	}
	top := lookup(root, entries[2], syscall.S_IFDIR|0555)
	if got := usenetEntries(t, top.(fs.NodeReaddirer)); len(got) != 0 {
		t.Fatalf("initial listing %v", got)
	}
	release, err := lib.Add(ctx, []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	probes := source.calls
	releases := usenetEntries(t, top.(fs.NodeReaddirer))
	if len(releases) != 1 || releases[0].Name != release.ID {
		t.Fatalf("catalog: %v", releases)
	}
	dir := lookup(top.(fs.NodeLookuper), releases[0], syscall.S_IFDIR|0555)
	files := usenetEntries(t, dir.(fs.NodeReaddirer))
	if len(files) != 1 || files[0].Name != "clip.mkv" {
		t.Fatalf("files: %v", files)
	}
	file := lookup(dir.(fs.NodeLookuper), files[0], syscall.S_IFREG|0644)
	access := file.(fs.NodeAccesser)
	for mask, want := range map[uint32]syscall.Errno{
		unix.F_OK:             0,
		unix.R_OK:             0,
		unix.W_OK:             syscall.EACCES,
		unix.R_OK | unix.W_OK: syscall.EACCES,
		unix.X_OK:             syscall.EACCES,
	} {
		if got := access.Access(ctx, mask); got != want {
			t.Fatalf("access(%d): %v want %v", mask, got, want)
		}
	}
	if got := file.(fs.NodeSetattrer).Setattr(ctx, nil, &fuse.SetAttrIn{}, &fuse.AttrOut{}); got != syscall.EROFS {
		t.Fatalf("setattr: %v", got)
	}
	for _, parent := range []fs.InodeEmbedder{top, dir} {
		if _, errno := parent.(fs.NodeLookuper).Lookup(ctx, "..", &fuse.EntryOut{}); errno != syscall.ENOENT {
			t.Fatalf("unknown child lookup: %v", errno)
		}
	}
	if root.Rmdir(ctx, "usenet") != syscall.EROFS ||
		top.(fs.NodeRmdirer).Rmdir(ctx, release.ID) != syscall.EROFS ||
		dir.(fs.NodeUnlinker).Unlink(ctx, "clip.mkv") != syscall.EROFS {
		t.Fatal("go-fuse defaults to success on unsupported removals")
	}
	for _, flags := range []uint32{syscall.O_WRONLY, syscall.O_RDWR, syscall.O_TRUNC, syscall.O_APPEND} {
		if _, _, errno := file.(fs.NodeOpener).Open(ctx, flags); errno != syscall.EROFS {
			t.Fatalf("open(%d): %v", flags, errno)
		}
	}
	handle, _, errno := file.(fs.NodeOpener).Open(ctx, syscall.O_RDONLY)
	if errno != 0 || source.calls != probes {
		t.Fatalf("open: %v calls=%d want %d", errno, source.calls, probes)
	}
	t.Cleanup(func() { _ = handle.(fs.FileReleaser).Release(context.Background()) })
	reader := file.(fs.NodeReader)
	for _, tc := range []struct {
		off  int64
		want string
	}{{6, "ta"}, {2, "\xdf\xa3da"}, {8, ""}, {0, "\x1a\x45\xdf\xa3"}} {
		result, errno := reader.Read(ctx, handle, make([]byte, 4), tc.off)
		if errno != 0 {
			t.Fatal(errno)
		}
		got, status := result.Bytes(nil)
		result.Done()
		if status != fuse.OK || string(got) != tc.want {
			t.Fatalf("offset %d: %v %q want %q", tc.off, status, got, tc.want)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, errno := reader.Read(cancelled, handle, make([]byte, 4), 0); errno != syscall.EINTR {
		t.Fatalf("cancelled read: %v", errno)
	}
	expired, stop := context.WithTimeout(ctx, 0)
	defer stop()
	if _, errno := reader.Read(expired, handle, make([]byte, 4), 0); errno != syscall.ETIMEDOUT {
		t.Fatalf("expired read: %v", errno)
	}
	if _, errno := reader.Read(ctx, handle, make([]byte, 4), -1); errno != syscall.EINVAL {
		t.Fatalf("negative offset: %v", errno)
	}
	source.fail = true
	if _, errno := reader.Read(ctx, handle, make([]byte, 4), 0); errno != syscall.EIO {
		t.Fatalf("failed read: %v", errno)
	}
}

func TestUsenetPrefetchRequiresContiguousReadsPerOpen(t *testing.T) {
	ctx := t.Context()
	source := &mountArticles{}
	lib, err := usenet.Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	release, err := lib.Add(ctx, []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	node := &usenetVideo{lib: lib, file: release.Files[0]}
	open := func() fs.FileHandle {
		t.Helper()
		h, _, errno := node.Open(ctx, syscall.O_RDONLY)
		if errno != 0 {
			t.Fatal(errno)
		}
		t.Cleanup(func() { _ = h.(fs.FileReleaser).Release(context.Background()) })
		return h
	}
	read := func(h fs.FileHandle, off int64, want bool) {
		t.Helper()
		source.prefetched = nil
		result, errno := node.Read(ctx, h, make([]byte, 1), off)
		if errno != 0 {
			t.Fatal(errno)
		}
		result.Done()
		ids := source.prefetched
		if want && (len(ids) != 1 || ids[0] != "b@example.invalid") || !want && len(ids) != 0 {
			t.Fatalf("read at %d: prefetch %v, want next article %t", off, ids, want)
		}
	}
	a, b := open(), open()
	read(a, 0, false)
	read(b, 1, false) // distinct open, not a continuation
	read(a, 1, true)
	read(a, 3, false) // forward seek
	read(a, 2, false) // backward seek
	read(a, 3, true)  // ends exactly at the article boundary
	read(nil, 0, false)
	read(nil, 1, false)
	source.fail = true
	if _, errno := node.Read(ctx, b, make([]byte, 1), 2); errno != syscall.EIO {
		t.Fatalf("failed read: %v", errno)
	}
	source.fail = false
	read(b, 3, false) // failed reads do not advance the handle
}

// TestUsenetKernelMount drives the HTTP import and the Linux FUSE bridge
// together. Only the article source is simulated. No live provider is used.
func TestUsenetKernelMount(t *testing.T) {
	if os.Getenv("FLODNI_TEST_USENET_FUSE") != "1" {
		t.Skip("set FLODNI_TEST_USENET_FUSE=1 on a host with /dev/fuse")
	}
	useFreshReadPath(t)
	withDirCache(t)
	prev := metaCache
	metaCache = cache.NewLRUCache(1<<20, time.Minute)
	t.Cleanup(func() { metaCache = prev })

	const stride = 1 << 20
	data := pattern(stride + 63)
	copy(data, "\x1a\x45\xdf\xa3")
	lib, err := usenet.Open(t.TempDir(), nzbFetch(func(_ context.Context, id string) (usenet.Article, error) {
		switch id {
		case "a@example.invalid":
			return usenet.Article{Data: data[:stride], Size: int64(len(data)), Part: 1, Total: 2}, nil
		case "b@example.invalid":
			return usenet.Article{Data: data[stride:], Size: int64(len(data)), Begin: stride, Part: 2, Total: 2}, nil
		}
		return usenet.Article{}, errors.New("unexpected article")
	}))
	if err != nil {
		t.Fatal(err)
	}
	mount := t.TempDir()
	root := &VirtualMkvRoot{sourcePath: t.TempDir(), usenet: lib}
	opts := fuseOptions(gc())
	opts.AllowOther = false
	server, err := fs.Mount(mount, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Unmount(); err != nil {
			t.Errorf("unmount: %v", err)
		}
	})

	rec := httptest.NewRecorder()
	newNZBHandler(&usenetRuntime{enabled: true, library: lib})(rec, httptest.NewRequest(http.MethodPost, "/api/library/nzb", strings.NewReader(mountNZB)))
	var reply struct {
		Files []struct{ Path string }
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &reply) != nil || len(reply.Files) != 1 {
		t.Fatalf("upload %d: %s", rec.Code, rec.Body.String())
	}
	f, err := os.Open(filepath.Join(mount, reply.Files[0].Path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	for _, offset := range []int64{stride + 10, stride - 31, 0} {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(io.LimitReader(f, int64(len(data)+1)))
		if err != nil || !bytes.Equal(got, data[offset:]) {
			t.Fatalf("offset %d: got %d bytes, err %v", offset, len(got), err)
		}
	}
}

func TestUsenetOpenRevalidatesCachedManifest(t *testing.T) {
	dir := t.TempDir()
	source := &mountArticles{}
	lib, err := usenet.Open(dir, source)
	if err != nil {
		t.Fatal(err)
	}
	r, err := lib.Add(t.Context(), []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	node := &usenetVideo{lib: lib, file: r.Files[0]}
	if _, err := lib.ReadAt(t.Context(), node.file, make([]byte, 1), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, r.ID+".json")); err != nil {
		t.Fatal(err)
	}
	before := source.calls
	h, _, errno := node.Open(t.Context(), syscall.O_RDONLY)
	if h != nil {
		_ = h.(fs.FileReleaser).Release(t.Context())
	}
	if h != nil || errno != syscall.EIO || source.calls != before {
		t.Fatalf("new handle used a stale cached manifest: %v", errno)
	}
}

func TestUsenetOpenPinsLayoutThroughCacheEviction(t *testing.T) {
	for _, change := range []string{"eviction", "removed", "corrupt"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			source := &sequentialUsenetSource{}
			lib, err := usenet.Open(dir, source)
			if err != nil {
				t.Fatal(err)
			}
			r, err := lib.Add(t.Context(), []byte(sequentialNZB))
			if err != nil {
				t.Fatal(err)
			}
			video := &usenetVideo{lib: lib, file: r.Files[0]}
			h := openSequentialUsenet(t, video)
			other := openSequentialUsenet(t, video)
			if h.file == nil || h.file == video.file || other.file != h.file {
				t.Fatal("parallel opens did not share the verified layout")
			}
			_ = other.Release(t.Context())
			readSequentialUsenet(t, video, h, 0, 1, 1)
			readSequentialUsenet(t, video, h, 1, 1, 1)
			hint := source.latestHint(t, 1, "b@example.invalid")
			if change == "eviction" {
				for i := range 12 {
					nzb := strings.Replace(sequentialNZB, "fixture.mkv", fmt.Sprintf("clip%d.mkv", i), 1)
					other, err := lib.Add(t.Context(), []byte(nzb))
					if err != nil {
						t.Fatal(err)
					}
					handle := openSequentialUsenet(t, &usenetVideo{lib: lib, file: other.Files[0]})
					_ = handle.Release(t.Context())
				}
			} else {
				path := filepath.Join(dir, r.ID+".json")
				if change == "removed" {
					err = os.Remove(path)
				} else {
					err = os.WriteFile(path, []byte("[]"), 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
				next, _, errno := video.Open(t.Context(), syscall.O_RDONLY)
				if next != nil || errno != syscall.EIO {
					t.Fatalf("new open accepted changed manifest: %v", errno)
				}
				readSequentialUsenet(t, video, h, 2, 1, 1)
				hint = source.latestHint(t, 2, "b@example.invalid")
			}
			finish, _, done := blockSequentialUsenetRead(t, video, h, 4, nil, "b@example.invalid")
			if source.retention(hint) != 1 {
				t.Error("seek lost the matching hint after eviction")
			}
			if errno := h.Release(t.Context()); errno != 0 {
				t.Fatal(errno)
			}
			if h.file != nil {
				t.Error("closed handle still owns the playback layout")
			}
			finish()
			checkSequentialUsenetResult(t, done, 0)
			if source.retention(hint) != 0 {
				t.Fatal("completed read kept the old transfer")
			}
		})
	}
}
