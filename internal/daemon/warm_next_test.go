package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/library"
	"flodni/internal/promtext"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

// Next episode (roadmap step 23): the decision, against a fake library, cache and
// warmer.

const (
	hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

func ep(show string, season, episode int, hash string, idx int) library.Item {
	return library.Item{
		Path: filepath.Join("/src/tv", show, "Season."+twoDigits(season), "x.mkv"),
		Size: 1 << 30, Hash: hash, FileIndex: idx, Season: season, Episode: episode,
		ModTime: time.Unix(1000, 0),
	}
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

type nextAdd struct {
	hash   string
	f      warmer.File
	ticket *warmer.NextTicket
	done   func()
}

type nextEnv struct {
	n       *nextEpisodeWarm
	items   []library.Item
	enabled bool
	same    bool
	roomErr error
	warm    bool
	listed  int
	adds    []nextAdd
	addOK   bool
}

func newNextEnv(items ...library.Item) *nextEnv {
	e := &nextEnv{items: items, addOK: true}
	n := newNextEpisodeWarm()
	n.on = func() (bool, bool) { return e.enabled, e.same }
	n.list = func() ([]library.Item, error) { e.listed++; return e.items, nil }
	n.room = func(warmup.FileKey, int64) (bool, error) { return e.warm, e.roomErr }
	n.add = func(hash string, f warmer.File, ticket *warmer.NextTicket, done func(), _ ...context.Context) bool {
		if !e.addOK {
			return false
		}
		e.adds = append(e.adds, nextAdd{hash, f, ticket, done})
		return true
	}
	n.logf = func(string, ...interface{}) {}
	e.n = n
	return e
}

func (e *nextEnv) count(o string) int64 { return e.n.counts[o].Load() }

func (e *nextEnv) total() (t int64) {
	for _, o := range nextOutcomes {
		t += e.count(o)
	}
	return t
}

func TestWarmNextOffByDefaultDoesNothing(t *testing.T) {
	e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 1))
	e.n.plan(warmup.FileKey{Hash: hashA, FileIdx: 1}, nil)
	if e.listed != 0 || len(e.adds) != 0 || e.total() != 0 {
		t.Fatalf("listed %d times, %d adds, %d counted: the switch is off", e.listed, len(e.adds), e.total())
	}
	// The switch itself defaults to off, whatever warm on add says.
	if on, _ := warmNextEnabled(); on {
		t.Fatal("warmNextEnabled is true without a config")
	}
}

func TestWarmNextQueuesTheNextEpisodeOnce(t *testing.T) {
	e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 3), ep("Other", 1, 2, hashA, 9))
	e.enabled = true
	k := warmup.FileKey{Hash: hashA, FileIdx: 1}
	e.n.plan(k, nil)
	if len(e.adds) != 1 || e.adds[0].hash != hashB || e.adds[0].f.Index != 3 || e.adds[0].f.Size != 1<<30 {
		t.Fatalf("adds = %+v, want one for %s/3", e.adds, hashB)
	}
	if e.count(nextQueued) != 1 {
		t.Fatalf("queued = %d", e.count(nextQueued))
	}
	// The same play again, or another episode of the show, while the fill runs.
	e.n.plan(k, nil)
	if len(e.adds) != 1 || e.count(nextInFlight) != 1 {
		t.Fatalf("a second fill started for the show: adds %d, in_flight %d", len(e.adds), e.count(nextInFlight))
	}
	// Once the fill is over the show may queue again.
	e.adds[0].done()
	e.n.plan(k, nil)
	if len(e.adds) != 2 {
		t.Fatalf("adds = %d after the fill ended, want 2", len(e.adds))
	}
}

func TestWarmNextSkipsASameTorrentPackByDefault(t *testing.T) {
	e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashA, 2))
	e.enabled = true
	k := warmup.FileKey{Hash: hashA, FileIdx: 1}
	e.n.plan(k, nil)
	if len(e.adds) != 0 || e.count(nextSameTorrent) != 1 {
		t.Fatalf("adds %d, same_torrent %d: a pack is skipped unless allowed", len(e.adds), e.count(nextSameTorrent))
	}
	e.same = true
	e.n.plan(k, nil)
	if len(e.adds) != 1 || e.adds[0].hash != hashA || e.adds[0].f.Index != 2 {
		t.Fatalf("adds = %+v, want the pack's file 2 with the switch on", e.adds)
	}
}

func TestWarmNextWithNoRoomSkipsAndFreesTheShow(t *testing.T) {
	e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 1))
	e.enabled, e.roomErr = true, warmup.ErrNoRoom
	e.n.plan(warmup.FileKey{Hash: hashA, FileIdx: 1}, nil)
	if len(e.adds) != 0 || e.count(nextNoRoom) != 1 {
		t.Fatalf("adds %d, no_room %d", len(e.adds), e.count(nextNoRoom))
	}
	e.roomErr = nil
	e.n.plan(warmup.FileKey{Hash: hashA, FileIdx: 1}, nil)
	if len(e.adds) != 1 {
		t.Fatal("the show stayed in flight after a skip")
	}
}

func TestWarmNextOtherOutcomes(t *testing.T) {
	t.Run("last episode, next season, and a movie", func(t *testing.T) {
		e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashA, 2), ep("Show", 2, 1, hashB, 1))
		e.enabled = true
		e.n.plan(warmup.FileKey{Hash: hashA, FileIdx: 2}, nil) // the last of season 1: season 2 episode 1
		if len(e.adds) != 1 || e.adds[0].hash != hashB {
			t.Fatalf("adds = %+v, want season 2 episode 1", e.adds)
		}
		e.adds[0].done()
		e.n.plan(warmup.FileKey{Hash: hashB, FileIdx: 1}, nil) // nothing after it
		if e.count(nextNone) != 1 {
			t.Fatalf("no_next = %d", e.count(nextNone))
		}
		before := e.total()
		e.n.plan(warmup.FileKey{Hash: "cc", FileIdx: 1}, nil) // not an episode of the library
		if e.total() != before {
			t.Fatal("a file that is no library episode was counted")
		}
	})
	t.Run("already warm", func(t *testing.T) {
		e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 1))
		e.enabled, e.warm = true, true
		e.n.plan(warmup.FileKey{Hash: hashA, FileIdx: 1}, nil)
		if len(e.adds) != 0 || e.count(nextAlreadyWarm) != 1 {
			t.Fatalf("adds %d, already_warm %d", len(e.adds), e.count(nextAlreadyWarm))
		}
	})
	t.Run("cache cannot be asked, or the warmer refuses", func(t *testing.T) {
		e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 1))
		e.enabled, e.roomErr = true, errors.New("boom")
		e.n.plan(warmup.FileKey{Hash: hashA, FileIdx: 1}, nil)
		e.roomErr, e.addOK = nil, false
		e.n.plan(warmup.FileKey{Hash: hashA, FileIdx: 1}, nil)
		if e.count(nextError) != 2 || e.count(nextQueued) != 0 {
			t.Fatalf("error %d, queued %d", e.count(nextError), e.count(nextQueued))
		}
	})
}

func TestWarmNextMetricHasEveryOutcome(t *testing.T) {
	var w promtext.Writer
	collectWarmNextProm(&w, nil)
	out := string(w.Bytes())
	if !strings.Contains(out, "flodni_warm_next_episode_withdrawn_total 0") {
		t.Fatal("missing withdrawal counter")
	}
	for _, o := range nextOutcomes {
		want := `flodni_warm_next_episode_total{outcome="` + o + `"} 0`
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in\n%s", want, out)
		}
	}
}

func (n *nextEpisodeWarm) stop(src *nextSource, received time.Time) {
	if finish := n.retire(src, received, false); finish != nil {
		finish()
	}
}

func TestWarmNextSkipOrders(t *testing.T) {
	for _, playFirst := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 2), ep("Show", 1, 3, hashA, 3), ep("Show", 1, 4, hashB, 4))
			e.enabled = true
			var a, b nextSource
			first, other := a.confirm(time.Now(), true, true), b.confirm(time.Now(), true, true)
			e.n.plan(fk(hashA, 1), first)
			if playFirst {
				e.n.plan(fk(hashA, 3), other)
				if len(e.adds) != 1 || e.adds[0].ticket.Withdrawn() {
					t.Fatal("play alone inferred a skip")
				}
			}
			e.n.stop(&a, time.Now().Add(time.Second))
			if !playFirst {
				e.n.plan(fk(hashA, 3), other)
			}
			synctest.Wait()
			if len(e.adds) != 2 || !e.adds[0].ticket.Withdrawn() || e.adds[1].f.Index != 4 {
				t.Fatal("skip did not release and retarget the show")
			}
			e.adds[0].done()
			if e.n.withdrawn.Load() != 1 {
				t.Fatal("missing withdrawal evidence")
			}
			e.n.plan(fk(hashA, 3), other)
			if len(e.adds) != 2 {
				t.Fatal("stale callback released newer work")
			}
			e.n.stop(&b, time.Now().Add(2*time.Second))
			if !e.adds[1].ticket.Withdrawn() {
				t.Fatal("replacement lost owner")
			}
			e.adds[1].done()
			if len(e.n.inflight) != 0 {
				t.Fatal("show retained")
			}
		})
	}
}

func TestWarmNextSharedAndDelayedAdmission(t *testing.T) {
	e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 2))
	e.enabled = true
	var a, b nextSource
	now := time.Now()
	first, other := a.confirm(now, true, true), b.confirm(now, true, true)
	e.n.plan(fk(hashA, 1), first)
	e.n.plan(fk(hashA, 1), other)
	e.n.stop(&a, now.Add(time.Second))
	if len(e.adds) != 1 || e.adds[0].ticket.Withdrawn() {
		t.Fatal("shared interest withdrawn")
	}
	e.n.stop(&b, now.Add(time.Second))
	if !e.adds[0].ticket.Withdrawn() {
		t.Fatal("last stop did not withdraw")
	}
	e.adds[0].done()
	e.n.plan(fk(hashA, 1), other)
	e.n.room = func(warmup.FileKey, int64) (bool, error) {
		e.n.stop(&a, now.Add(3*time.Second))
		return false, nil
	}
	e.n.plan(fk(hashA, 1), a.confirm(now.Add(2*time.Second), true, true))
	if len(e.adds) != 1 || len(e.n.inflight) != 0 {
		t.Fatal("stop before admission leaked work")
	}
}

func TestWarmNextWebhookStop(t *testing.T) {
	for _, mode := range []string{"exact", "duplicate play", "multiple handles", "ambiguous stop", "wrong section", "duplicate name"} {
		t.Run(mode, func(t *testing.T) {
			path, key := playedEnv(t)
			e := newNextEnv(ep("Show", 1, 2, key.Hash, key.FileIdx), ep("Show", 1, 3, hashB, 1))
			e.enabled = true
			old := warmNext
			warmNext = e.n
			t.Cleanup(func() { warmNext = old })
			add := e.n.add
			queued := make(chan struct{})
			e.n.add = func(hash string, f warmer.File, ticket *warmer.NextTicket, done func(), guards ...context.Context) bool {
				ok := add(hash, f, ticket, done, guards...)
				close(queued)
				return ok
			}
			postWebhook(t, evPayload("media.play"))
			select {
			case <-queued:
			case <-time.After(time.Second):
				t.Fatal("no warm request")
			}
			stop := evPayload("media.stop")
			var handle *MkvHandle
			switch mode {
			case "duplicate play":
				postWebhook(t, evPayload("media.play"))
			case "multiple handles":
				for range 2 {
					h := &MkvHandle{path: path}
					handle = h
					app.activeHandles.Store(h, true)
					t.Cleanup(func() { app.activeHandles.Delete(h) })
				}
			case "wrong section":
				stop = strings.Replace(stop, `"show"`, `"movie"`, 1)
			case "duplicate name":
				other := filepath.Join("/mnt/tv/Other", filepath.Base(path))
				app.playbackRegistry.Store(other, &PlaybackState{Path: other})
				t.Cleanup(func() { app.playbackRegistry.Delete(other) })
			case "ambiguous stop":
				stop = strings.Replace(stop, `"Part":[`, `"Part":[{"file":"another"},`, 1)
			}
			postWebhook(t, stop)
			if handle != nil {
				app.activeHandles.Delete(handle)
				postWebhook(t, stop)
			}
			if e.adds[0].ticket.Withdrawn() != (mode == "exact") {
				t.Fatal("wrong stop attribution")
			}
			e.adds[0].done()
		})
	}
}

func TestWarmNextSkipRechecksAlternate(t *testing.T) {
	for _, reason := range []string{"stopped", "policy", "no room", "same torrent disabled"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 2), ep("Show", 1, 3, hashB, 3), ep("Show", 1, 4, hashB, 4))
				e.enabled, e.same = true, true
				var a, b nextSource
				at := time.Now()
				e.n.plan(fk(hashA, 1), a.confirm(at, true, true))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				e.n.warmContext = func(string) context.Context { return ctx }
				e.n.plan(fk(hashB, 3), b.confirm(at, true, true))
				switch reason {
				case "stopped":
					e.n.stop(&b, at.Add(time.Second))
				case "policy":
					cancel()
				case "no room":
					e.roomErr = warmup.ErrNoRoom
				case "same torrent disabled":
					e.same = false
				}
				e.n.discard = func() { e.adds[0].done() }
				e.n.stop(&a, at.Add(2*time.Second))
				synctest.Wait()
				if len(e.adds) != 1 || len(e.n.inflight) != 0 || e.n.withdrawn.Load() != 1 {
					t.Fatal("unsafe or stopped alternate retained work")
				}
			})
		})
	}
}

// Hold the start after the health transition, while a resume completes
// for the same file. Only the original start will run the planner.
func TestWarmNextResumeDuringHandoff(t *testing.T) {
	path, key := playedEnv(t)
	raw, _ := app.playbackRegistry.Load(path)
	ps := raw.(*PlaybackState)
	e := newNextEnv(ep("Show", 1, 2, key.Hash, key.FileIdx), ep("Show", 1, 3, hashB, 1))
	e.enabled = true
	wait := make(chan struct{})
	early := earlyPlexStarts{pending: map[string]*earlyPlexStart{path: {done: wait}}}
	done := make(chan bool, 1)
	at := time.Now()
	start := e.n.event(path, at)
	go func() { done <- early.confirmMatched(path, ps, at, true, start) }()
	func() {
		defer close(wait)
		waitUntil(t, "health transition", ps.GetStatus)
		early.mu.Lock()
		delete(early.pending, path)
		early.mu.Unlock()
		now := at.Add(time.Second)
		if early.confirmMatched(path, ps, now, false, e.n.event(path, now)) {
			t.Fatal("resume started another play")
		}
	}()
	if !<-done || start.owner == nil {
		t.Fatal("handoff lost the first start")
	}
	e.n.plan(key, start.owner)
	if len(e.adds) != 1 || e.count(nextStopped) != 0 {
		t.Fatal("resume retired the only planner")
	}
	swept := false
	e.n.discard = func() {
		for _, mu := range []interface {
			TryLock() bool
			Unlock()
		}{&ps.mu, &plays.mu, &e.n.mu} {
			if !mu.TryLock() {
				t.Fatal("sweep under playback or warming lock")
			}
			mu.Unlock()
		}
		swept = true
	}
	ps.stopWebhook(path, e.n.event(path, at.Add(2*time.Second)))
	if !swept {
		t.Fatal("missing sweep")
	}
	if !e.adds[0].ticket.Withdrawn() {
		t.Fatal("resume lost the original owner")
	}
	e.adds[0].done()
}

// markPlayEnded takes resumeMu after releasing the playback locks. A
// replay must not inherit the previous play's interest during that gap.
func TestWarmNextReplayDuringStop(t *testing.T) {
	path, key := playedEnv(t)
	raw, _ := app.playbackRegistry.Load(path)
	ps := raw.(*PlaybackState)
	e := newNextEnv(ep("Show", 1, 2, key.Hash, key.FileIdx), ep("Show", 1, 3, hashB, 1))
	e.enabled = true
	start := func(at time.Time) {
		ev := e.n.event(path, at)
		if !app.earlyPlex.confirmMatched(path, ps, at, true, ev) || ev.owner == nil {
			t.Fatal("missing start")
		}
		e.n.plan(key, ev.owner)
	}
	at := time.Now()
	start(at)
	if len(e.adds) != 1 {
		t.Fatal("no initial request")
	}
	done := make(chan struct{})
	stop := e.n.event(path, at.Add(time.Second))
	resumeMu.Lock()
	go func() { defer close(done); ps.stopWebhook(path, stop) }()
	func() {
		defer func() { resumeMu.Unlock(); <-done }()
		waitUntil(t, "stop transition", func() bool { return !ps.GetStatus() })
		select {
		case <-done:
			t.Fatal("stop did not block on retirement")
		default:
		}
		start(at.Add(2 * time.Second))
	}()
	if len(e.adds) != 2 || !e.adds[0].ticket.Withdrawn() || e.adds[1].ticket.Withdrawn() {
		t.Fatal("stop lost the original generation or retired the replay")
	}
	e.adds[0].done()
	ps.stopWebhook(path, e.n.event(path, at.Add(3*time.Second)))
	if !e.adds[1].ticket.Withdrawn() {
		t.Fatal("orphaned interest prevented replay withdrawal")
	}
	e.adds[1].done()
}

func TestWarmNextResumeAfterDelayedStop(t *testing.T) {
	path, key := playedEnv(t)
	raw, _ := app.playbackRegistry.Load(path)
	ps := raw.(*PlaybackState)
	e := newNextEnv(ep("Show", 1, 2, key.Hash, key.FileIdx), ep("Show", 1, 3, hashB, 1))
	e.enabled = true
	at := time.Now()
	confirm := func(after time.Duration, play, wantStart bool) {
		t.Helper()
		ev := e.n.event(path, at.Add(after))
		if ps.confirmWebhook(ev.received, play, false, ev) != wantStart || ev.owner == nil {
			t.Fatal("unexpected playback transition")
		}
		if wantStart {
			e.n.plan(key, ev.owner)
		}
	}
	confirm(0, true, true)
	// Receipt order is fixed before parsing. The first stop finishes
	// parsing after the resume that followed it.
	delayed := e.n.event(path, at.Add(time.Second))
	confirm(2*time.Second, false, false)
	ps.stopWebhook(path, delayed)
	if ps.GetStatus() || len(e.adds) != 1 || e.adds[0].ticket.Withdrawn() {
		t.Fatal("late stop must leave the newer warming interest live")
	}
	confirm(3*time.Second, false, true)
	ps.stopWebhook(path, e.n.event(path, at.Add(4*time.Second)))
	if len(e.adds) != 1 || !e.adds[0].ticket.Withdrawn() || len(e.n.inflight) != 0 {
		t.Fatal("orphaned pre-resume owner blocked withdrawal")
	}
	e.adds[0].done()
}
