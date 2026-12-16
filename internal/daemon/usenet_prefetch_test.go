package daemon

import (
	"context"
	"errors"
	"sync"
	"syscall"
	"testing"
	"time"

	"flodni/internal/usenet"
)

const sequentialNZB = `<nzb><file subject="fixture.mkv"><segments>
	<segment bytes="16" number="1">a@example.invalid</segment>
	<segment bytes="16" number="2">b@example.invalid</segment>
	<segment bytes="16" number="3">c@example.invalid</segment>
	<segment bytes="16" number="4">d@example.invalid</segment>
</segments></file></nzb>`

type observedUsenetHint struct {
	id       string
	ctx      context.Context
	retained int // protected by sequentialUsenetSource.mu
}

type sequentialUsenetSource struct {
	mu    sync.Mutex
	hints []*observedUsenetHint
}

func (*sequentialUsenetSource) CheckAvailable(ctx context.Context, _ []string) error {
	return ctx.Err()
}

func (s *sequentialUsenetSource) PrefetchContext(ctx context.Context, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() == nil {
		s.hints = append(s.hints, &observedUsenetHint{id: id, ctx: ctx})
	}
}

func (s *sequentialUsenetSource) KeepPrefetch(ctx context.Context, matches func(string) bool) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.hints) == 0 {
		return func() {}
	}
	hint := s.hints[len(s.hints)-1]
	if hint.ctx.Err() != nil || ctx.Err() != nil || !matches(hint.id) {
		return func() {}
	}
	hint.retained++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		hint.retained--
	}
}

func (s *sequentialUsenetSource) latestHint(t *testing.T, wantCount int, wantID string) *observedUsenetHint {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.hints) != wantCount {
		t.Fatalf("hint count = %d, want %d", len(s.hints), wantCount)
	}
	if wantCount == 0 {
		return nil
	}
	hint := s.hints[wantCount-1]
	if hint.id != wantID {
		t.Fatalf("next article = %q, want %q", hint.id, wantID)
	}
	return hint
}

func (s *sequentialUsenetSource) retention(hint *observedUsenetHint) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return hint.retained
}

type usenetReadControlKey struct{}
type usenetReadControl struct {
	entered chan string
	finish  chan struct{}
	err     error
}

func (*sequentialUsenetSource) Fetch(ctx context.Context, id string) (usenet.Article, error) {
	if control, ok := ctx.Value(usenetReadControlKey{}).(*usenetReadControl); ok {
		control.entered <- id
		select {
		case <-control.finish:
		case <-ctx.Done():
			return usenet.Article{}, ctx.Err()
		}
		if control.err != nil {
			return usenet.Article{}, control.err
		}
	}
	if err := ctx.Err(); err != nil {
		return usenet.Article{}, err
	}
	const data = "\x1a\x45\xdf\xa3abcdefghijkl"
	if id == "" || id[0] < 'a' || id[0] > 'd' {
		return usenet.Article{}, errors.New("unexpected article")
	}
	part := int(id[0] - 'a')
	start := 4 * part
	return usenet.Article{Data: []byte(data[start : start+4]), Size: int64(len(data)), Begin: int64(start), Part: part + 1, Total: 4}, nil
}

func newSequentialUsenetVideo(t *testing.T) (*usenetVideo, *sequentialUsenetSource) {
	t.Helper()
	source := &sequentialUsenetSource{}
	lib, err := usenet.Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	release, err := lib.Add(t.Context(), []byte(sequentialNZB))
	if err != nil {
		t.Fatal(err)
	}
	return &usenetVideo{lib: lib, file: release.Files[0]}, source
}

func openSequentialUsenet(t *testing.T, video *usenetVideo) *usenetHandle {
	t.Helper()
	handle, _, errno := video.Open(t.Context(), syscall.O_RDONLY)
	if errno != 0 {
		t.Fatal(errno)
	}
	h := handle.(*usenetHandle)
	t.Cleanup(func() { _ = h.Release(context.Background()) })
	return h
}

func readSequentialUsenet(t *testing.T, video *usenetVideo, h *usenetHandle, off int64, size int, wantSize int) {
	t.Helper()
	result, errno := video.Read(t.Context(), h, make([]byte, size), off)
	if errno != 0 {
		t.Fatalf("read at %d: %v", off, errno)
	}
	defer result.Done()
	if n := result.Size(); n != wantSize {
		t.Fatalf("read at %d: %d bytes, want %d", off, n, wantSize)
	}
}

func blockSequentialUsenetRead(t *testing.T, video *usenetVideo, h *usenetHandle, off int64, fetchErr error, wantID string) (finish func(), cancel func(), done <-chan syscall.Errno) {
	t.Helper()
	control := &usenetReadControl{entered: make(chan string, 1), finish: make(chan struct{}), err: fetchErr}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), usenetReadControlKey{}, control))
	t.Cleanup(cancel)
	result := make(chan syscall.Errno, 1)
	go func() {
		read, errno := video.Read(ctx, h, make([]byte, 1), off)
		if read != nil {
			read.Done()
		}
		result <- errno
	}()
	select {
	case id := <-control.entered:
		if id != wantID {
			t.Fatalf("read at %d fetched %q, want %q", off, id, wantID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("foreground read did not enter the fixture provider")
	}
	return func() { close(control.finish) }, cancel, result
}

func checkSequentialUsenetResult(t *testing.T, done <-chan syscall.Errno, want syscall.Errno) {
	t.Helper()
	select {
	case got := <-done:
		if got != want {
			t.Fatalf("read errno = %v, want %v", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("foreground read did not return")
	}
}

func TestUsenetPrefetchSeekCancelsBeforeDemandReturns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		off      int64
		article  string
		retained int
		fail     bool
		cancel   bool
		want     syscall.Errno
	}{
		{"different article", 8, "c@example.invalid", 0, false, false, 0},
		{"different article fails", 8, "c@example.invalid", 0, true, false, syscall.EIO},
		{"same hinted article", 4, "b@example.invalid", 1, false, false, 0},
		{"same hinted article canceled", 4, "b@example.invalid", 1, false, true, syscall.EINTR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video, source := newSequentialUsenetVideo(t)
			h := openSequentialUsenet(t, video)
			readSequentialUsenet(t, video, h, 0, 1, 1)
			source.latestHint(t, 0, "")
			readSequentialUsenet(t, video, h, 1, 1, 1)
			hint := source.latestHint(t, 1, "b@example.invalid")
			if hint.ctx.Err() != nil {
				t.Fatal("speculation inherited the completed syscall context")
			}
			var fetchErr error
			if tc.fail {
				fetchErr = errors.New("article unavailable")
			}
			finish, cancel, done := blockSequentialUsenetRead(t, video, h, tc.off, fetchErr, tc.article)
			if hint.ctx.Err() != context.Canceled {
				t.Fatal("the old generation survived the start of a seek")
			}
			if got := source.retention(hint); got != tc.retained {
				t.Fatalf("old transfer retention = %d, want %d", got, tc.retained)
			}
			if tc.cancel {
				cancel()
			} else {
				finish()
			}
			checkSequentialUsenetResult(t, done, tc.want)
			if source.retention(hint) != 0 {
				t.Fatal("foreground read leaked its transfer retention")
			}
			source.latestHint(t, 1, "b@example.invalid")
		})
	}
}

func TestUsenetPrefetchReadMissAndEOFResetSequence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		cancel bool
		want   syscall.Errno
	}{
		{"failed", errors.New("body unavailable"), false, syscall.EIO},
		{"canceled", nil, true, syscall.EINTR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			video, source := newSequentialUsenetVideo(t)
			h := openSequentialUsenet(t, video)
			readSequentialUsenet(t, video, h, 0, 1, 1)
			readSequentialUsenet(t, video, h, 1, 1, 1)
			hint := source.latestHint(t, 1, "b@example.invalid")
			finish, cancel, done := blockSequentialUsenetRead(t, video, h, 2, tc.err, "a@example.invalid")
			if tc.cancel {
				cancel()
			} else {
				finish()
			}
			checkSequentialUsenetResult(t, done, tc.want)
			if hint.ctx.Err() != context.Canceled {
				t.Fatal("an unsuccessful read kept its previous hint")
			}
			readSequentialUsenet(t, video, h, 2, 1, 1)
			source.latestHint(t, 1, "b@example.invalid")
			readSequentialUsenet(t, video, h, 3, 1, 1)
			hint = source.latestHint(t, 2, "b@example.invalid")
			readSequentialUsenet(t, video, h, video.file.Size, 1, 0)
			if hint.ctx.Err() != context.Canceled {
				t.Fatal("an EOF seek kept the previous hint")
			}
			source.latestHint(t, 2, "b@example.invalid")
		})
	}
}

func TestUsenetPrefetchReadToEOFClosesGeneration(t *testing.T) {
	video, source := newSequentialUsenetVideo(t)
	h := openSequentialUsenet(t, video)
	readSequentialUsenet(t, video, h, 0, 1, 1)
	readSequentialUsenet(t, video, h, 1, 1, 1)
	hint := source.latestHint(t, 1, "b@example.invalid")
	readSequentialUsenet(t, video, h, 2, int(video.file.Size), int(video.file.Size)-2)
	if hint.ctx.Err() != context.Canceled {
		t.Fatal("the last successful read did not end its hint generation")
	}
	source.latestHint(t, 1, "b@example.invalid")
}

func TestUsenetPrefetchIgnoresReorderedCompletions(t *testing.T) {
	video, source := newSequentialUsenetVideo(t)
	h := openSequentialUsenet(t, video)
	readSequentialUsenet(t, video, h, 0, 1, 1)
	finish, _, done := blockSequentialUsenetRead(t, video, h, 1, nil, "a@example.invalid")
	readSequentialUsenet(t, video, h, 2, 1, 1)
	source.latestHint(t, 0, "")
	finish()
	checkSequentialUsenetResult(t, done, 0)
	source.latestHint(t, 0, "")
	readSequentialUsenet(t, video, h, 3, 1, 1)
	source.latestHint(t, 1, "b@example.invalid")
}

func TestUsenetPrefetchReleaseIsPerOpenAndIdempotent(t *testing.T) {
	video, source := newSequentialUsenetVideo(t)
	first, second := openSequentialUsenet(t, video), openSequentialUsenet(t, video)
	warmReleases := 0
	first.releaseWarmup = func() { warmReleases++ }
	readSequentialUsenet(t, video, first, 0, 1, 1)
	readSequentialUsenet(t, video, first, 1, 1, 1)
	firstHint := source.latestHint(t, 1, "b@example.invalid")
	readSequentialUsenet(t, video, second, 8, 1, 1)
	readSequentialUsenet(t, video, second, 9, 1, 1)
	secondHint := source.latestHint(t, 2, "d@example.invalid")
	finish, _, done := blockSequentialUsenetRead(t, video, first, 2, nil, "a@example.invalid")
	for range 2 {
		if errno := first.Release(t.Context()); errno != 0 {
			t.Fatal(errno)
		}
	}
	if firstHint.ctx.Err() != context.Canceled || secondHint.ctx.Err() != nil || warmReleases != 1 {
		t.Fatal("release failed to isolate the closed handle's hint and warmup hold")
	}
	finish()
	checkSequentialUsenetResult(t, done, 0)
	readSequentialUsenet(t, video, first, 3, 1, 1)
	readSequentialUsenet(t, video, first, 4, 1, 1)
	source.latestHint(t, 2, "d@example.invalid")
	readSequentialUsenet(t, video, second, 10, 1, 1)
	thirdHint := source.latestHint(t, 3, "d@example.invalid")
	if thirdHint.ctx != secondHint.ctx {
		t.Fatal("unrelated close replaced the second open's hint generation")
	}
	if errno := second.Release(t.Context()); errno != 0 || secondHint.ctx.Err() != context.Canceled {
		t.Fatalf("second open did not cancel its own hint: %v", errno)
	}
}
