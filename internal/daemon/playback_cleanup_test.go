package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"flodni/internal/gostorm/torr"

	"github.com/anacrolix/torrent"
)

func playbackCleanupStore(t *testing.T) {
	t.Helper()
	newTestApp(t)
	useTestGlobals(t)
	prev := stateDB
	stateDB = testStore(t, filepath.Join(t.TempDir(), "playback.db"))
	t.Cleanup(func() { stateDB = prev })
}

func TestResumeSeedRejectsWrongOwner(t *testing.T) {
	for _, order := range []string{"matching", "other hash", "replaced entry"} {
		t.Run(order, func(t *testing.T) {
			newTestApp(t)
			useTestGlobals(t)
			h := newTestHandle("/test/resume.mkv")
			h.hash = kaHashA
			ps := &PlaybackState{Path: h.path, Hash: h.hash, LastSeekOff: 3 * gb}
			if order == "other hash" {
				ps.Hash = kaHashB
			}
			app.playbackRegistry.Store(h.path, ps)
			if order == "replaced entry" {
				app.playbackRegistry.Store(h.path, &PlaybackState{Path: h.path, Hash: kaHashB})
			}
			want := order == "matching"
			if got := h.seedResumeAnchor(ps, ps.LastSeekOff); got != want || (h.lastOff == ps.LastSeekOff) != want {
				t.Fatalf("seeded=%t, offset=%d, want seeded=%t", got, h.lastOff, want)
			}
		})
	}
}

func TestResumeClearMatchesObservedPosition(t *testing.T) {
	for _, change := range []string{"none", "live seek", "replaced owner", "database seek", "database replacement", "database only"} {
		t.Run(change, func(t *testing.T) {
			playbackCleanupStore(t)
			h := newTestHandle("/test/heal.mkv")
			h.hash = kaHashA
			observed := h.size - 1
			ps := &PlaybackState{Path: h.path, Hash: h.hash, LastSeekOff: observed, IsStopped: true}
			app.playbackRegistry.Store(h.path, ps)
			savePlaybackStateToDB(ps)
			wantRAM, wantDB, wantHash := int64(0), int64(0), h.hash
			switch change {
			case "live seek":
				ps.LastSeekOff = 2 * gb
				wantRAM, wantDB = ps.LastSeekOff, observed
			case "replaced owner":
				app.playbackRegistry.Store(h.path, &PlaybackState{Path: h.path, Hash: h.hash})
				wantRAM, wantDB = observed, observed
			case "database seek", "database replacement":
				if change == "database seek" {
					wantDB = 3 * gb
				} else {
					wantDB, wantHash = observed, kaHashB
				}
				rec, err := stateDB.LoadPlaybackStateByPath(h.path)
				if err != nil || rec == nil {
					t.Fatalf("load original position: %+v, %v", rec, err)
				}
				rec.LastSeekOff, rec.Hash = wantDB, wantHash
				if err := stateDB.SavePlaybackState(rec); err != nil {
					t.Fatal(err)
				}
			case "database only":
				ps = nil
			}
			if h.seedResumeAnchor(ps, observed) {
				t.Fatal("a tail probe anchored the pump")
			}
			if ps != nil && ps.LastSeekOff != wantRAM {
				t.Errorf("memory offset=%d, want %d", ps.LastSeekOff, wantRAM)
			}
			row, err := stateDB.LoadPlaybackStateByPath(h.path)
			if err != nil || row == nil || row.LastSeekOff != wantDB || row.Hash != wantHash || !row.IsStopped {
				t.Errorf("stored position=%+v, err=%v, want hash %s offset %d and stopped", row, err, wantHash, wantDB)
			}
		})
	}
}

func TestPlaybackExpiryKeepsFreshOwner(t *testing.T) {
	for _, active := range []bool{false, true} {
		policy := "inactive"
		if active {
			policy = "active"
		}
		for _, change := range []string{"expired", "replacement", "reopened", "confirmed", "read", "handle arrived"} {
			if active && (change == "confirmed" || change == "read" || change == "handle arrived") {
				continue
			}
			t.Run(policy+"/"+change, func(t *testing.T) {
				playbackCleanupStore(t)
				cm := NewCleanupManager(logger, nil, nil)
				const path = "/test/expire.mkv"
				now := time.Now()
				snapshot := &PlaybackState{Path: path, Hash: kaHashA, OpenedAt: now.Add(-25 * time.Hour)}
				current := snapshot
				// Changes after the sweep has selected its candidate.
				switch change {
				case "replacement":
					current = &PlaybackState{Path: path, Hash: kaHashB, OpenedAt: now, LastSeekOff: 3 * gb}
				case "reopened":
					current.OpenedAt = now
				case "confirmed":
					current.ConfirmedAt = now
				case "read":
					cm.UpdateActivity(path)
				}
				if active || change == "handle arrived" {
					registerHandle(t, &MkvHandle{path: path})
				}
				app.playbackRegistry.Store(path, current)
				savePlaybackStateToDB(current)
				cancelled := false
				pump := &NativePumpState{cancel: func() { cancelled = true }}
				app.activePumps.Store(path, pump)
				t.Cleanup(func() { app.activePumps.Delete(path) })
				expired := change == "expired"
				if got := cm.prunePlayback(path, snapshot, active, now); got != expired {
					t.Errorf("pruned=%t, want %t", got, expired)
				}
				if v, ok := app.playbackRegistry.Load(path); ok == expired || ok && v != current {
					t.Error("unexpected registry owner after expiry")
				}
				if expired {
					// A save captured before the sweep must not restore the retired row.
					savePlaybackStateToDB(snapshot)
				}
				row, err := stateDB.LoadPlaybackStateByPath(path)
				if err != nil || (row == nil) != expired || row != nil && (row.Hash != current.Hash || row.LastSeekOff != current.LastSeekOff) {
					t.Errorf("unexpected playback row after expiry: %+v, %v", row, err)
				}
				wantCancel := expired && !active
				if v, ok := app.activePumps.Load(path); ok == wantCancel || ok && v != pump || cancelled != wantCancel {
					t.Errorf("pump present=%t cancelled=%t, want cancellation=%t", ok, cancelled, wantCancel)
				}
			})
		}
	}
}

func TestOrphanCancellationDoesNotDropNewPump(t *testing.T) {
	newTestApp(t)
	const path = "/test/replaced-pump.mkv"
	t.Cleanup(func() { app.activePumps.Delete(path) })
	next := &NativePumpState{}
	old := &NativePumpState{cancel: func() { app.activePumps.Store(path, next) }}
	app.activePumps.Store(path, old)
	if !terminateOrphanPump(path, old) {
		t.Fatal("orphan was not cancelled")
	}
	if v, _ := app.activePumps.Load(path); v != next {
		t.Fatal("orphan teardown removed the new pump")
	}
}

func TestPlaybackExpiryCannotCancelPumpPublishedDuringSQL(t *testing.T) {
	playbackCleanupStore(t)
	cm := NewCleanupManager(logger, nil, nil)
	const path = "/test/expiry-handoff.mkv"
	now := time.Now()
	old := &PlaybackState{Path: path, Hash: kaHashA, OpenedAt: now.Add(-16 * time.Minute)}
	app.playbackRegistry.Store(path, old)
	app.activePumps.Store(path, &NativePumpState{})
	t.Cleanup(func() { app.activePumps.Delete(path) })
	savePlaybackStateToDB(old)
	conn, err := stateDB.SQL().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waiting := stateDB.SQL().Stats().WaitCount
	done := make(chan bool, 1)
	go func() { done <- cm.prunePlayback(path, old, false, now) }()
	replacement := &PlaybackState{Path: path, Hash: kaHashB, OpenedAt: now}
	cancelled := false
	next := &NativePumpState{cancel: func() { cancelled = true }}
	func() {
		defer func() {
			_ = conn.Close()
			if !<-done {
				t.Error("old state did not expire")
			}
		}()
		waitUntil(t, "expiry to reach SQLite", func() bool {
			return stateDB.SQL().Stats().WaitCount > waiting
		})
		app.playbackRegistry.Store(path, replacement)
		app.activePumps.Store(path, next)
		// The connection is still finishing a replacement write when the
		// old owner's expiry reaches SQLite.
		if _, err := conn.ExecContext(t.Context(), "UPDATE playback_states SET hash = ?, last_seek_off = ? WHERE path = ?", kaHashB, 3*gb, path); err != nil {
			t.Fatal(err)
		}
	}()
	if v, _ := app.activePumps.Load(path); v != next || cancelled {
		t.Fatal("late expiry cancelled or removed the new pump")
	}
	if v, _ := app.playbackRegistry.Load(path); v != replacement {
		t.Fatal("late expiry removed the new playback")
	}
	row, err := stateDB.LoadPlaybackStateByPath(path)
	if err != nil || row == nil || row.Hash != kaHashB || row.LastSeekOff != 3*gb {
		t.Fatalf("late expiry removed the new resume position: %+v, %v", row, err)
	}
}

func TestResumeClearSerializesWithSave(t *testing.T) {
	playbackCleanupStore(t)
	h := newTestHandle("/test/repair-serialization.mkv")
	h.hash = kaHashA
	observed := h.size - 1
	ps := &PlaybackState{Path: h.path, Hash: h.hash, LastSeekOff: observed}
	app.playbackRegistry.Store(h.path, ps)
	savePlaybackStateToDB(ps)
	conn, err := stateDB.SQL().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	waiting := stateDB.SQL().Stats().WaitCount
	done := make(chan bool, 1)
	go func() { done <- h.seedResumeAnchor(ps, observed) }()
	defer func() {
		_ = conn.Close()
		if <-done {
			t.Error("tail probe anchored the pump")
		}
	}()
	waitUntil(t, "tail repair to reach SQLite", func() bool {
		return stateDB.SQL().Stats().WaitCount > waiting
	})
	// An older save must finish before the repair, and any later save
	// must snapshot the new position. No reader should wait for SQLite.
	mu := playbackWriteLock(h.path)
	if mu.TryLock() {
		mu.Unlock()
		t.Error("tail repair bypassed playback persistence ordering")
	}
	if !ps.mu.TryLock() {
		t.Fatal("tail repair held the playback lock while waiting for SQLite")
	}
	ps.mu.Unlock()
}

func TestOrphanCancellationKeepsReattachedPump(t *testing.T) {
	newTestApp(t)
	h := newTestHandle("/test/reattached.mkv")
	cancelled := false
	pump := &NativePumpState{cancel: func() { cancelled = true }}
	app.activePumps.Store(h.path, pump)
	t.Cleanup(func() { app.activePumps.Delete(h.path) })
	// A new Open reuses the captured pump while expiry waits for SQL.
	registerHandle(t, h)
	pumpCreationMu.Lock()
	attached := h.attachToExistingPump(pump)
	pumpCreationMu.Unlock()
	if !attached {
		t.Fatal("new handle did not attach")
	}
	t.Cleanup(h.uncountOpen)
	if terminateOrphanPump(h.path, pump) || cancelled || pumpStateFor(h.path) != pump {
		t.Fatal("late expiry cancelled a pump reused by a new handle")
	}
}

func TestPlaybackExpiryKeepsLiveTorrentPriority(t *testing.T) {
	const expired = "/test/ep1.mkv"
	for _, tc := range []struct {
		name, path, hash string
		keep             bool
	}{
		{"sibling episode", "/test/ep2.mkv", kaHashA, true},
		{"reopened episode", expired, kaHashA, true},
		{"unrelated torrent", "/test/other.mkv", kaHashB, false},
		{"no readers", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newTestApp(t)
			useTestGlobals(t)
			cm := NewCleanupManager(logger, nil, nil)
			tr := &torr.Torrent{Torrent: new(torrent.Torrent)}
			tr.IsPriority.Store(true)
			// A reader can appear after the idle entry has been claimed.
			if tc.path != "" {
				registerHandle(t, &MkvHandle{path: tc.path, hash: tc.hash})
			}
			cm.dropExpiredPriority(kaHashA, tr)
			if got := tr.IsPriority.Load(); got != tc.keep {
				t.Fatalf("torrent priority = %t, want %t", got, tc.keep)
			}
		})
	}
}
