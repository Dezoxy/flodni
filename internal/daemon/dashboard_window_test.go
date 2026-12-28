package daemon

import (
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDashboardWindow(t *testing.T) {
	setupDashboardPlayback(t)
	now := time.Now()
	s, h := qualityTorrent("/private/fixture.mkv")
	h.openedAt, h.openID = now.Add(-2*time.Minute), 1
	s.play.timingOrigin = playTimingAt(h.openedAt)
	s.play.timeline.delivery(1, playTimingAt(now.Add(-3*time.Second)), 1, false, true)
	s.play.timeline.failure(2, playTimingAt(now))
	s.play.matched.Store(1)
	s.play.failures.Store(1)
	s.failedReads.Store(1)
	older := now.Add(-time.Minute - time.Second)
	fuseReadsInFlight.Store(&older, h)
	defer fuseReadsInFlight.Delete(&older)
	newer := now.Add(-time.Second)
	fuseReadsInFlight.Store(&newer, h)
	defer fuseReadsInFlight.Delete(&newer)
	_, views := dashboardSessions(true)
	rows := dashboardPlayback(views, nil)
	rows[0].Plex = &dashboardPlexPlayback{observedAt: newer, State: "unknown", buffering: true}
	before := windowReaders(true)
	got := before.snapshot(1, rows, now)
	if got == nil || got.PlexAgeMS == nil || *got.PlexAgeMS != 1000 ||
		!reflect.DeepEqual(got.Sessions[0], &[4]any{int64(60000), int64(3000), int64(0), 1}) {
		t.Fatal("missing bounded pending read, seek, terminal failure or buffering report")
	}
	// Checked demand can end in EIO without a swarm verdict.
	rows[0].FailedReads = 0
	if got := before.snapshot(1, rows, now); got == nil || got.Sessions[0][2] != int64(0) {
		t.Fatal("lost terminal play failure without swarm failure")
	}
	s.play.matched.Store(0)
	if got := before.snapshot(1, rows, now); got == nil || got.Sessions[0][2] != nil {
		t.Fatal("accepted unmatched failure evidence")
	}
	s.play.matched.Store(1)
	if _, ok := getDashboard(t)["playback_window"]; ok || windowReaders(false).snapshot(1, rows, now) != nil ||
		before.snapshot(2, rows, now) != nil {
		t.Fatal("unexpected visibility or partial sample")
	}
	rows[0].Plex.observedAt = now.Add(-10 * time.Second)
	if before.snapshot(1, rows, now) != nil {
		t.Fatal("accepted expired player report")
	}
	rows[0].Plex = nil
	ttffRegister(h.path, 100, s.hash, 1, false, false)
	before = windowReaders(true)
	if got := before.snapshot(1, rows, now); got == nil ||
		!reflect.DeepEqual(got.Sessions[0], &[4]any{int64(60000), nil, nil, 4}) {
		t.Fatal("joined a previous open")
	}
	other := &MkvHandle{path: h.path, openHash: h.openHash, openedAt: newer, openID: 2}
	app.activeHandles.Store(other, true)
	if before.snapshot(1, rows, now) != nil {
		t.Fatal("accepted a changed generation")
	}
	if got := windowReaders(true).snapshot(1, rows, now); got == nil ||
		!reflect.DeepEqual(got.Sessions[0], &[4]any{nil, nil, nil, 2}) {
		t.Fatal("attributed reads on ambiguous path")
	}
	app.activeHandles.Delete(h)
	if before.snapshot(1, rows, now) != nil {
		t.Fatal("accepted a replacement handle")
	}
	if got := windowReaders(true).snapshot(1, rows, now); got == nil ||
		!reflect.DeepEqual(got.Sessions[0], &[4]any{nil, nil, nil, 4}) {
		t.Fatal("reused a pending read from another handle")
	}
}

func TestDashboardWindowUsenet(t *testing.T) {
	setupDashboardPlayback(t)
	u := openUsenetSession("usenet/fixture.mkv", 10)
	defer u.release()
	u.record(time.Now(), 4, 5, true, 0)
	u.record(time.Now(), 8, 8, false, syscall.EIO)
	now := time.Now()
	fuseReadsInFlight.Store(&now, u)
	defer fuseReadsInFlight.Delete(&now)
	_, rows := dashboardUsenetPlayback(true, nil, nil)
	before := windowReaders(true)
	got := before.snapshot(1, rows, now)
	if got == nil || got.Sessions[0] == nil || got.Sessions[0][0] != int64(0) ||
		got.Sessions[0][1] == nil || got.Sessions[0][2] == nil || got.PlexAgeMS != nil {
		t.Fatal("lost Usenet read timing or real zero")
	}
	rows[0].FailedReads = 0
	if got := before.snapshot(1, rows, now); got == nil || got.Sessions[0][2] != nil {
		t.Fatal("accepted Usenet failure without failed demand")
	}
	for range 2 * dashboardSessionLimit {
		started := now
		fuseReadsInFlight.Store(&started, struct{}{})
		defer fuseReadsInFlight.Delete(&started)
	}
	if before.snapshot(1, rows, now) != nil {
		t.Fatal("used truncated pending reads")
	}
}

func TestDashboardWindowReplay(t *testing.T) {
	setupDashboardPlayback(t)
	s, h := qualityTorrent("/private/replay.mkv")
	h.openedAt, h.openID = time.Now().Add(-time.Minute), 2
	s.play.timingOrigin = playTimingAt(h.openedAt)
	s.play.timeline.failure(1, playTimingAt(time.Now()))
	s.play.matched.Store(1)
	s.play.failures.Store(1)
	s.failedReads.Store(1)
	_, views := dashboardSessions(true)
	rows := dashboardPlayback(views, nil)
	before := windowReaders(true)
	s.playStopped.Store(true)
	if windowReaders(true).snapshot(1, rows, time.Now()) != nil {
		t.Fatal("accepted stopped session")
	}
	confirmPlay(h.path, s.hash, true)
	if before.snapshot(1, rows, time.Now()) != nil {
		t.Fatal("accepted a replay transition during sampling")
	}
	now := time.Now()
	s.replay.Load().play.timeline.delivery(2, playTimingAt(now), 1, false, true)
	got := windowReaders(true).snapshot(1, rows, now)
	if got == nil || !reflect.DeepEqual(got.Sessions[0], &[4]any{nil, int64(0), nil, 4}) {
		t.Fatal("lost fresh evidence or reused a pre-stop failure")
	}
}

func TestDashboardWindowBounds(t *testing.T) {
	setupDashboardPlayback(t)
	now := time.Now()
	s, h := qualityTorrent("/private/bounds.mkv")
	h.openedAt, h.openID = now.Add(-time.Minute), 1
	before := windowReaders(true)
	rows := []dashboardSession{{Source: "torrent", sessionID: s.id}}
	if got := before.snapshot(1, rows, now); got == nil || got.Sessions[0][0] != nil {
		t.Fatal("no pending read must not become zero")
	}
	if windowAge(time.Minute) != int64(60000) || windowAge(time.Minute+1) != nil || windowAge(-1) != nil {
		t.Fatal("misleading time outside the window")
	}
	if got := before.snapshot(1, []dashboardSession{{Source: "torrent", sessionID: s.id + 1}}, now); got != nil {
		t.Fatal("matched a different session")
	}
	extra := &MkvHandle{path: strings.Repeat("x", qualityPathLimit+1)}
	app.activeHandles.Store(extra, true)
	if windowReaders(true) != nil {
		t.Fatal("used an incomplete census")
	}
	app.activeHandles.Delete(extra)
	for range 2 * dashboardSessionLimit {
		retired := &MkvHandle{}
		retired.released.Store(true)
		app.activeHandles.Store(retired, true)
	}
	if windowReaders(true) != nil {
		t.Fatal("used a truncated handle walk")
	}
}

func TestDashboardWindowUsenetCompletionOrder(t *testing.T) {
	setupDashboardPlayback(t)
	u := openUsenetSession("usenet/fixture.mkv", 10)
	defer u.release()
	// Simulate a later callback having acquired the lock first.
	later := time.Now().Add(time.Minute)
	u.lastFailure, u.lastSeek = later, later
	u.record(time.Now(), 2, 4, true, 0)
	u.record(time.Now(), 6, 6, false, syscall.ETIMEDOUT)
	if u.lastFailure != later || u.lastSeek != later {
		t.Fatal("late callback rewound the latest observed event")
	}
}
