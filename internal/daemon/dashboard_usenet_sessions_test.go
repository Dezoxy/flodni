package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/usenet"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

func TestDashboardUsenetSessions(t *testing.T) {
	setupDashboardPlayback(t)
	source := &deliveryArticles{}
	lib, err := usenet.Open(t.TempDir(), source)
	if err != nil {
		t.Fatal(err)
	}
	release, err := lib.Add(t.Context(), []byte(mountNZB))
	if err != nil {
		t.Fatal(err)
	}
	dir := &usenetDir{lib: lib, release: release}
	fs.NewNodeFS(dir, &fs.Options{})
	child, errno := dir.Lookup(t.Context(), release.Files[0].Name, &fuse.EntryOut{})
	if errno != 0 {
		t.Fatal(errno)
	}
	node := child.Operations().(*usenetVideo)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, errno := node.Open(cancelled, syscall.O_RDONLY); errno != syscall.EINTR {
		t.Fatalf("cancelled open = %v", errno)
	}
	if _, _, errno := node.Open(t.Context(), syscall.O_WRONLY); errno != syscall.EROFS {
		t.Fatalf("write open = %v", errno)
	}
	before := time.Now().UnixNano()
	first := openSequentialUsenet(t, node)
	second := openSequentialUsenet(t, node)
	total, views := openUsenetSessions(2)
	if total != 2 || len(views) != 2 || views[0].ID == 0 || views[0].ID == views[1].ID || views[0].OpenedAt < before ||
		views[0].Path != "usenet/"+release.ID+"/"+release.Files[0].Name || views[1].Path != views[0].Path {
		t.Fatal("duplicate handles missing or missing private open identity")
	}
	calls := source.calls
	if rows := dashboardRows(t, 2, false); len(rows) != 0 {
		t.Fatal("open listener exposed Usenet handles")
	}
	rows := dashboardRows(t, 2, true)
	if source.calls != calls || len(rows) != 2 {
		t.Fatal("dashboard touched provider or lost handle")
	}
	data, err := json.Marshal(rows)
	if err != nil || strings.Contains(string(data), release.ID) || strings.Contains(string(data), release.Files[0].Name) {
		t.Fatal("private release or filename escaped")
	}
	row := rows[0].(map[string]any)
	if row["source"] != "usenet" || row["title"] != "Hidden title" || row["confirmed"] != false {
		t.Fatalf("unexpected display identity: %v", row)
	}
	for _, k := range []string{"ahead_bytes", "frontier_offset", "last_read_offset", "player_offset", "first_byte_ms", "peers", "seeders", "rate_bps"} {
		if v, ok := row[k]; !ok || v != nil {
			t.Errorf("%s should be null", k)
		}
	}
	for _, k := range []string{"path", "id", "opened_at", "player_label"} {
		if _, ok := row[k]; ok {
			t.Errorf("unexpected private field %s", k)
		}
	}
	readSequentialUsenet(t, node, first, 2, 4, 4)
	readSequentialUsenet(t, node, first, 6, 4, 2)
	readSequentialUsenet(t, node, first, 8, 4, 0)
	if _, errno := node.Read(cancelled, first, make([]byte, 2), 0); errno != syscall.EINTR {
		t.Fatal(errno)
	}
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	if _, errno := node.Read(expired, first, make([]byte, 2), 0); errno != syscall.ETIMEDOUT {
		t.Fatal(errno)
	}
	source.failSecond = true
	buf := make([]byte, 8)
	if result, errno := node.Read(t.Context(), first, buf, 0); errno != syscall.EIO || result != nil || buf[0] != 0x1a {
		t.Fatal("expected a discarded partial read")
	}
	rows = dashboardRows(t, 2, true)
	firstRow := rows[0].(map[string]any)
	if firstRow["bytes_served"] != float64(6) || firstRow["reads"] != float64(2) || firstRow["failed_reads"] != float64(2) ||
		firstRow["first_byte_ms"] == nil || firstRow["last_read_offset"] != float64(6) || rows[1].(map[string]any)["reads"] != float64(0) {
		t.Fatalf("cross-handle or failed-read accounting: %v", rows)
	}
	for range 2 {
		if errno := first.Release(t.Context()); errno != 0 {
			t.Fatal(errno)
		}
	}
	total, remaining := openUsenetSessions(1)
	if total != 1 || len(remaining) != 1 || remaining[0].ID != views[1].ID {
		t.Fatal("release affected another open")
	}
	if errno := second.Release(t.Context()); errno != 0 {
		t.Fatal(errno)
	}
	if got := dashboardRows(t, 0, true); len(got) != 0 {
		t.Fatal("closed handle still visible")
	}
}

func TestDashboardUsenetMixedLimit(t *testing.T) {
	setupDashboardPlayback(t)
	video, _ := newSequentialUsenetVideo(t)
	for range 70 {
		openSequentialUsenet(t, video)
	}
	openAheadSession("/private/opaque.mkv", 2000, 0, -1, time.Minute)
	if total, got := openUsenetSessions(65); total != 70 || len(got) != 65 {
		t.Fatalf("private overflow count: %d / %d", len(got), total)
	}
	rows := dashboardRows(t, 71, true)
	if len(rows) != 64 || rows[0].(map[string]any)["source"] == "usenet" || rows[63].(map[string]any)["source"] != "usenet" {
		t.Fatal("shared cap or oldest-first order lost")
	}
	if rows := dashboardRows(t, 71, false); len(rows) != 0 {
		t.Fatal("rows exposed without authentication")
	}
}

func TestDashboardUsenetStallAndConcurrentRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		video, _ := newSequentialUsenetVideo(t)
		h := openSequentialUsenet(t, video)
		readSequentialUsenet(t, video, h, 0, 1, 1)
		finish, _, done := blockSequentialUsenetRead(t, video, h, 8, nil, "c@example.invalid")
		time.Sleep(time.Second + time.Millisecond)
		finish()
		checkSequentialUsenetResult(t, done, 0)
		finish, _, done = blockSequentialUsenetRead(t, video, h, 9, nil, "c@example.invalid")
		time.Sleep(time.Second)
		finish()
		checkSequentialUsenetResult(t, done, 0)
		_, rows := openUsenetSessions(1)
		if len(rows) != 1 || rows[0].Stalls != 1 || rows[0].StallsAfterSeek != 1 || rows[0].MaxStallMS != 1001 {
			t.Fatalf("unexpected stall timing: %+v", rows)
		}
		finish, _, done = blockSequentialUsenetRead(t, video, h, 10, errors.New("unavailable"), "c@example.invalid")
		if errno := h.Release(t.Context()); errno != 0 {
			t.Fatal(errno)
		}
		finish()
		checkSequentialUsenetResult(t, done, syscall.EIO)
		if total, rows := openUsenetSessions(1); total != 0 || len(rows) != 0 {
			t.Fatal("late completion restored released handle")
		}
	})
}
