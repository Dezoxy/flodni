package daemon

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"flodni/internal/promtext"
)

func TestUsenetQualityCounters(t *testing.T) {
	setupDashboardPlayback(t)
	video, _ := newSequentialUsenetVideo(t)
	h := openSequentialUsenet(t, video)
	snapshot := func() map[string]int64 {
		t.Helper()
		var w promtext.Writer
		collectUsenetProm(&w)
		if err := promtext.Lint(w.Bytes()); err != nil {
			t.Fatal(err)
		}
		out := make(map[string]int64)
		for line := range strings.SplitSeq(string(w.Bytes()), "\n") {
			name, value, _ := strings.Cut(line, " ")
			if strings.HasPrefix(name, "flodni_usenet_fuse_") || strings.HasPrefix(name, "flodni_usenet_playback_") {
				n, err := strconv.ParseInt(value, 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				out[name] = n
			}
		}
		if len(out) != 8 {
			t.Fatalf("expected eight fixed series, got %v", out)
		}
		return out
	}
	before := snapshot()
	timeouts := fuseTimeoutSnapshot(t)
	finish, _, done := blockSequentialUsenetRead(t, video, h, 0, errors.New("private failure"), "a@example.invalid")
	finish()
	checkSequentialUsenetResult(t, done, syscall.EIO)
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	if _, errno := video.Read(expired, h, make([]byte, 1), 0); errno != syscall.ETIMEDOUT {
		t.Fatal(errno)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, errno := video.Read(cancelled, h, make([]byte, 1), 0); errno != syscall.EINTR {
		t.Fatal(errno)
	}
	start := time.Now().Add(-2 * ttffStallDuration)
	h.session.record(start, 0, 1, true, 0)
	h.session.record(start, 1, 2, false, 0)
	h.session.record(start, 2, 2, false, syscall.EIO)
	after := snapshot()
	timeouts.check(t, fuseTimeoutCounts{total: 1})
	for name, want := range map[string]int64{
		`flodni_usenet_fuse_read_failures_total{reason="eio"}`:             1,
		`flodni_usenet_fuse_read_failures_total{reason="timeout"}`:         1,
		`flodni_usenet_fuse_read_stalls_total{cause="seek"}`:               1,
		`flodni_usenet_fuse_read_stalls_total{cause="other"}`:              1,
		`flodni_usenet_playback_failures_total{reason="local"}`:            2,
		`flodni_usenet_playback_failures_total{reason="article_missing"}`:  0,
		`flodni_usenet_playback_failures_total{reason="provider_timeout"}`: 0,
		`flodni_usenet_playback_failures_total{reason="provider_other"}`:   0,
	} {
		if n, ok := after[name]; !ok || n-before[name] != want {
			t.Errorf("%s: got %d (present=%t), want %d", name, n-before[name], ok, want)
		}
	}
}
