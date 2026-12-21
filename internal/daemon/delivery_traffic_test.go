package daemon

import (
	"context"
	"errors"
	"syscall"
	"testing"
	"time"

	"flodni/internal/usenet"
	"flodni/internal/warmup"

	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestDeliveryTorrentPaths(t *testing.T) {
	useEngineReadPath(t)
	resetSessionState(t)
	h := engineHandle("/test/delivery.mkv", 100*mb)
	h.hash, h.usesWarmup = useDiskWarmup(t), true
	s := &TTFFSession{path: h.path, hash: h.hash, size: h.size}
	sessions.Store(h.path, s)
	writeHead(t, h.hash, h.fileID, 8192)
	tail := warmup.TailStart(h.size)
	warmup.DiskWarmup.WriteTail(h.hash, h.fileID, wantPattern(8192, tail), tail, h.size)
	before := deliverySnapshot()
	readBytes(t, h, 4096, 0)
	readBytes(t, h, 2048, tail)
	h.usesWarmup = false
	readBytes(t, h, 256*1024, 0)
	readBytes(t, h, 1024, 0) // served from the preceding fetch's read-ahead window
	want := deliveryStats{
		WarmupHeadBytes: 4096, WarmupTailBytes: 2048,
		FetchBytes: 256 * 1024, RAMBytes: 1024,
		TorrentBytes: 4096 + 2048 + 256*1024 + 1024,
	}
	if got := s.deliverySnapshot(); got != want {
		t.Fatalf("session delivery = %+v, want %+v", got, want)
	}
	before.TorrentBytes += want.TorrentBytes
	before.WarmupHeadBytes += want.WarmupHeadBytes
	before.WarmupTailBytes += want.WarmupTailBytes
	before.FetchBytes += want.FetchBytes
	before.RAMBytes += want.RAMBytes
	if got := deliverySnapshot(); got != before {
		t.Fatalf("process delivery = %+v, want %+v", got, before)
	}
}

func TestDeliveryColdDemand(t *testing.T) {
	node, _ := useColdScan(t, true, 2)
	h := openColdScan(t, node)
	want := deliverySnapshot()
	readColdScan(t, h, 0, 4096)
	want.TorrentBytes += 4096
	want.FetchBytes += 4096
	if got := deliverySnapshot(); got != want {
		t.Fatalf("delivery = %+v, want %+v", got, want)
	}
}

func TestDeliveryTorrentCommitsOnlyFinalResult(t *testing.T) {
	useTestGlobals(t)
	resetSessionState(t)
	prev := readInnerCall
	t.Cleanup(func() { readInnerCall = prev })
	for _, tc := range []struct {
		name        string
		failRefill  bool
		cancelCause error
		errno       syscall.Errno
	}{
		{name: "mixed source repair"},
		{name: "unserved prefix", failRefill: true, errno: syscall.EIO},
		{name: "cancelled after assembly", cancelCause: context.Canceled, errno: syscall.EINTR},
		{name: "timed out after assembly", cancelCause: errFuseReadTimeout, errno: syscall.ETIMEDOUT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			h := readHandle("/test/repair-delivery.mkv", 1000)
			s := &TTFFSession{path: h.path, size: h.size}
			sessions.Store(h.path, s)
			defer sessions.Delete(h.path)
			readInnerCall = func(h *MkvHandle, ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
				if off == 0 {
					ttffRead(h.path, srcWarmupHead, time.Millisecond, 10, off, stallRoleSecond).stage(ctx)
					return fuse.ReadResultData(dest[:10]), 0
				}
				if tc.failRefill {
					return nil, syscall.EIO
				}
				ttffRead(h.path, srcRACacheHit, time.Millisecond, len(dest), off, stallRoleSecond).stage(ctx)
				if tc.cancelCause != nil {
					cancel(tc.cancelCause)
				}
				return fuse.ReadResultData(dest), 0
			}
			want := deliverySnapshot()
			result, errno := h.Read(ctx, make([]byte, 100), 0)
			if errno != tc.errno {
				t.Fatalf("errno = %v, want %v", errno, tc.errno)
			}
			var wantSession deliveryStats
			if errno == 0 {
				if result.Size() != 100 {
					t.Fatalf("repaired size = %d", result.Size())
				}
				result.Done()
				want.TorrentBytes += 100
				want.WarmupHeadBytes += 10
				want.RAMBytes += 90
				wantSession = deliveryStats{TorrentBytes: 100, WarmupHeadBytes: 10, RAMBytes: 90}
			}
			if got := deliverySnapshot(); got != want {
				t.Errorf("process delivery = %+v, want %+v", got, want)
			}
			if got := s.deliverySnapshot(); got != wantSession {
				t.Errorf("session delivery = %+v, want %+v", got, wantSession)
			}
			if s.bytesWarmupHead.Load() != 10 {
				t.Error("inner-read TTFF counters changed")
			}
		})
	}
}

func TestDeliveryUnknownWithoutSession(t *testing.T) {
	useTestGlobals(t)
	fakeReadInner(t, pattern(15), 15)
	h := readHandle("/test/unknown.mkv", 15)
	want := deliverySnapshot()
	readBytes(t, h, 30, 0)
	want.TorrentBytes += 15
	want.UnknownBytes += 15
	if got := deliverySnapshot(); got != want {
		t.Fatalf("delivery = %+v, want %+v", got, want)
	}
}

type deliveryArticles struct {
	mountArticles
	failSecond bool
}

func (a *deliveryArticles) Fetch(ctx context.Context, id string) (usenet.Article, error) {
	if a.failSecond && id == "b@example.invalid" {
		return usenet.Article{}, errors.New("unavailable")
	}
	return a.mountArticles.Fetch(ctx, id)
}

type deliveryHeadStore struct{ warmTestStore }

func (s *deliveryHeadStore) Save(ctx context.Context, key [32]byte, offset int64, data []byte) bool {
	return offset == 0 && s.warmTestStore.Save(ctx, key, offset, data)
}

func TestDeliveryUsenetCountsOnlyReturnedBytes(t *testing.T) {
	want := deliverySnapshot()
	source := &deliveryArticles{}
	lib, err := usenet.Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	lib.SetWindowStore(&deliveryHeadStore{warmTestStore{records: make(map[[32]byte]warmTestRecord)}})
	release, err := lib.Add(t.Context(), []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	video := &usenetVideo{lib: lib, file: release.Files[0]}
	h := openSequentialUsenet(t, video)
	readSequentialUsenet(t, video, h, 2, 4, 4)
	readSequentialUsenet(t, video, h, 6, 4, 2)
	readSequentialUsenet(t, video, h, 8, 4, 0)
	readSequentialUsenet(t, video, h, 0, 0, 0)
	source.failSecond = true
	buf := make([]byte, 8)
	if result, errno := video.Read(t.Context(), h, buf, 0); result != nil || errno != syscall.EIO || buf[0] != 0x1a {
		t.Fatalf("expected discarded partial read, got %v, %v, prefix %x", result, errno, buf[0])
	}
	want.UsenetBytes += 6
	want.UsenetDiskBytes += 2
	want.UsenetUnknownBytes += 4
	if got := deliverySnapshot(); got != want {
		t.Fatalf("delivery = %+v, want %+v", got, want)
	}
}
