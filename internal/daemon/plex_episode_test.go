package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flodni/internal/library"
	"flodni/internal/vfs"
	"flodni/internal/warmup"
	"github.com/hanwen/go-fuse/v2/fuse"
)

const episodeSeriesID = "tt0000000"

func mappedEpisodeEvent(event, part string) string {
	return fmt.Sprintf(`{"event":%q,"Metadata":{"librarySectionType":"show","year":"2020","parentIndex":"1","index":"5228","Guid":[{"id":"imdb://%s"}],"Media":[{"Part":[{"file":%q}]}]}}`, event, episodeSeriesID, part)
}

// Keep the previous episode's handle registered after Plex stops it. Both
// files are warm opens in the same pack and carry the same series ID.
func TestEarlyPlexMappedEpisode(t *testing.T) {
	for _, event := range []string{"media.play", "media.resume"} {
		for _, before := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/before_open=%t", event, before), func(t *testing.T) {
				n, engine, _ := earlyPlexFixture(t)
				n.vMeta.ImdbID = episodeSeriesID
				base := library.EpisodeFilename("Example Show", 1, 5227, testHash[:8])
				prior := &vfs.Metadata{
					Path: filepath.Join(filepath.Dir(n.vMeta.Path), base), ImdbID: episodeSeriesID,
					URL: strings.Replace(n.vMeta.URL, "index=2", "index=1", 1), Size: 100 * mb,
				}
				old := openColdScan(t, &VirtualMkvNode{vMeta: prior})
				postWebhook(t, pmPayload("media.play", base, episodeSeriesID))
				if !playbackConfirmed(old.path) {
					t.Fatal("prior episode was not confirmed")
				}
				postWebhook(t, pmPayload("media.stop", base, episodeSeriesID))
				if _, ok := app.playbackRegistry.Load(old.path); !ok || playbackConfirmed(old.path) {
					t.Fatal("expected a stopped sibling in the registry")
				}
				if !before {
					openColdScan(t, n)
				}
				rule := playRule(t, mappedEpisodeEvent(event, "/series/episode.mkv"))
				if playbackConfirmed(old.path) {
					t.Fatal("shared series ID reconfirmed the stopped sibling")
				}
				if before {
					if rule != ruleNone || engine.wakeCount() != 1 || app.earlyPlex.pending[n.vMeta.Path] == nil {
						t.Fatal("missing target was not parked as one unmatched receipt")
					}
					openColdScan(t, n)
					if engine.readerCount() != 1 {
						t.Fatal("recovered start did not start its reader")
					}
				} else if rule != rulePathMap {
					t.Fatal("open target did not match by path map")
				}
				if !playbackConfirmed(n.vMeta.Path) || !sessionForRead(n.vMeta.Path).confirmed.Load() ||
					playbackConfirmed(old.path) || len(app.earlyPlex.pending) != 0 || engine.wakeCount() != 2 {
					t.Fatal("expected only the mapped episode to be confirmed")
				}
			})
		}
	}
}

func TestEarlyPlexMappedEpisodeStop(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	const part = "/series/episode.mkv"
	postWebhook(t, mappedEpisodeEvent("media.play", part))
	other := filepath.Join(filepath.Dir(n.vMeta.Path), "Example_Show_S01E5227.mkv")
	sibling := &PlaybackState{Path: other, Hash: testHash, ImdbID: episodeSeriesID, IsHealthy: true}
	app.playbackRegistry.Store(other, sibling)
	postWebhook(t, mappedEpisodeEvent("media.stop", part))
	openColdScan(t, n)
	if !sibling.GetStatus() || playbackConfirmed(n.vMeta.Path) || engine.readerCount() != 0 || len(app.earlyPlex.pending) != 0 {
		t.Fatal("stop must cancel only the mapped episode and leave its sibling playing")
	}
}

func TestEarlyPlexMappedEpisodeOverridesWeakerMatches(t *testing.T) {
	for _, scenario := range []string{"bootstrap", "fuzzy", "linked", "other directory", "stale index", "library basename"} {
		t.Run(scenario, func(t *testing.T) {
			n, _, link := earlyPlexFixture(t)
			path := filepath.Join(filepath.Dir(n.vMeta.Path), "Example_Show_S01E5227.mkv")
			id, part := episodeSeriesID, "/series/episode.mkv"
			switch scenario {
			case "bootstrap":
				id = ""
			case "linked":
				app.playbackRegistry.Store(lkA, &PlaybackState{Path: lkA, ImdbID: id})
				linkedNames(path)
			case "other directory":
				path = filepath.Join(t.TempDir(), filepath.Base(n.vMeta.Path))
			case "stale index":
				path = n.vMeta.Path
			case "library basename":
				target, err := os.Readlink(link)
				if err != nil {
					t.Fatal(err)
				}
				part = "/series/" + filepath.Base(path)
				pmLink(t, filepath.Dir(link), filepath.Base(path), target)
				openColdScan(t, n)
			}
			sibling := &PlaybackState{Path: path, Hash: testHash, ImdbID: id}
			app.playbackRegistry.Store(path, sibling)
			tailFillTargets.Store(path, tailFillTarget{hash: testHash, fileID: 1, size: n.vMeta.Size})
			t.Cleanup(func() { tailFillTargets.Delete(path) })
			payload := mappedEpisodeEvent("media.play", part)
			if scenario == "fuzzy" {
				payload = strings.Replace(payload, `"Guid":[{"id":"imdb://`+id+`"}]`, `"grandparentTitle":"Example Show"`, 1)
			}
			rule := playRule(t, payload)
			if sibling.GetStatus() || sibling.GetImdbID() != id || fileStates.IsPlayed(warmup.FileKey{Hash: testHash, FileIdx: 1}) {
				t.Fatal("weaker match changed or marked the wrong episode")
			}
			if scenario == "library basename" {
				if rule != rulePathMap || !playbackConfirmed(n.vMeta.Path) || !fileStates.IsPlayed(warmup.FileKey{Hash: testHash, FileIdx: 2}) {
					t.Fatal("verified target lost to the library file name")
				}
			} else if rule != ruleNone || app.earlyPlex.pending[n.vMeta.Path] == nil {
				t.Fatal("missing or stale target must use the guarded handoff")
			}
		})
	}
}

// A second Open can replace the resolved file while the session for
// the same path and hash still belongs to the first file.
func TestEarlyPlexMappedEpisodeSessionConflict(t *testing.T) {
	for _, event := range []string{"media.play", "media.stop", "idle refresh"} {
		t.Run(event, func(t *testing.T) {
			n, _, _ := earlyPlexFixture(t)
			old := *n.vMeta
			old.URL = strings.Replace(old.URL, "index=2", "index=1", 1)
			old.Size = 100 * mb
			openColdScan(t, &VirtualMkvNode{vMeta: &old})
			s := sessionForRead(old.Path)
			if event == "media.stop" {
				postWebhook(t, pmPayload("media.play", filepath.Base(old.Path), ""))
				if !s.confirmed.Load() {
					t.Fatal("first file was not playing")
				}
			}
			h := openColdScan(t, n)
			id, _ := tailFillTargets.Load(h.path)
			if sessionForRead(h.path) != s || s.fileIndex != 1 || id != (tailFillTarget{testHash, 2, h.size}) {
				t.Fatal("expected a retained session and a replacement file")
			}
			if event == "idle refresh" {
				s.closeSession()
				now := ttffNow
				t.Cleanup(func() { ttffNow = now })
				ttffNow = func() time.Time {
					ttffNow = now
					postWebhook(t, mappedEpisodeEvent("media.play", "/series/episode.mkv"))
					return now()
				}
				next := sessionForRead(h.path)
				if next == nil || next.resumedFrom != s.id || next.confirmed.Load() || playbackConfirmed(h.path) {
					t.Fatal("idle refresh hid the conflicting session identity")
				}
				return
			}
			postWebhook(t, mappedEpisodeEvent(event, "/series/episode.mkv"))
			if s.playStopped.Load() || s.confirmed.Load() != (event == "media.stop") || playbackConfirmed(h.path) != (event == "media.stop") {
				t.Fatal("mapped event changed the session for a different file")
			}
		})
	}
}

func TestEarlyPlexMappedEpisodeIdleResume(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	h := openColdScan(t, n)
	s := sessionForRead(h.path)
	s.closeSession()
	if rule := playRule(t, mappedEpisodeEvent("media.resume", "/series/episode.mkv")); rule != rulePathMap || !playbackConfirmed(h.path) {
		t.Fatal("matching idle handle could not resume")
	}
	if next := sessionForRead(h.path); next == nil || next.resumedFrom != s.id || !next.confirmed.Load() {
		t.Fatal("resumed reader lost its confirmation")
	}
}

func TestEarlyPlexMappedEpisodeColdPolicyChange(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	coldRelease = func(string) bool { return true }
	h := openColdScan(t, n)
	t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
	postWebhook(t, mappedEpisodeEvent("media.play", "/series/episode.mkv"))
	readColdScan(t, h, 0, 256*1024)
	if !playbackConfirmed(h.path) || h.cold == nil || !h.cold.resolved.Load() || !h.hasSlot.Load() {
		t.Fatal("expected a confirmed, resolved cold reader")
	}
	coldRelease = func(string) bool { return false }
	postWebhook(t, mappedEpisodeEvent("media.stop", "/series/episode.mkv"))
	if playbackConfirmed(h.path) {
		t.Fatal("policy change hid the playing file from its mapped stop")
	}
	waitUntil(t, "mapped stop to release the slot", func() bool { return !h.hasSlot.Load() })
}

func TestEarlyPlexMappedEpisodeRestoredStop(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	prev := stateDB
	stateDB = testStore(t, filepath.Join(t.TempDir(), "playback.db"))
	t.Cleanup(func() { stateDB = prev })
	path := n.vMeta.Path
	at := time.Now().Add(-time.Minute)
	savePlaybackStateToDB(&PlaybackState{Path: path, Hash: testHash, IsHealthy: true, OpenedAt: at, ConfirmedAt: at})
	restorePlaybackStates(stateDB)
	if !playbackConfirmed(path) {
		t.Fatal("expected a healthy restored entry")
	}
	if rule := playRule(t, mappedEpisodeEvent("media.resume", "/series/episode.mkv")); rule != ruleNone {
		t.Fatal("a restored path and hash authorized a new confirmation")
	}
	postWebhook(t, mappedEpisodeEvent("media.stop", "/series/episode.mkv"))
	row, err := stateDB.LoadPlaybackStateByPath(path)
	openColdScan(t, n)
	if err != nil || row == nil || row.IsHealthy || !row.IsStopped || playbackConfirmed(path) || engine.readerCount() != 0 {
		t.Fatal("missed restored stop allowed a scan to start playback")
	}
}

func TestEarlyPlexMappedEpisodeDelayedStop(t *testing.T) {
	for _, event := range []string{"play", "resume"} {
		for _, when := range []string{"normal", "recovered", "anonymous departure", "named departure"} {
			t.Run(event+"/"+when, func(t *testing.T) {
				n, _, _ := earlyPlexFixture(t)
				var h *MkvHandle
				if when != "recovered" {
					h = openColdScan(t, n)
				}
				hadViewer := when == "anonymous departure" || when == "named departure"
				if hadViewer {
					earlyViewerEvent(t, "play", "a")
				}
				var stopViewer string
				if when == "named departure" {
					stopViewer = "a"
				}
				// A later receipt can even complete the handoff while
				// the earlier stop is still resolving the library link.
				coldRelease = func(string) bool {
					coldRelease = func(string) bool { return false }
					earlyViewerEvent(t, event, "")
					if when == "recovered" {
						h = openColdScan(t, n)
						t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
					}
					return false
				}
				earlyViewerEvent(t, "stop", stopViewer)
				if h == nil || !playbackConfirmed(h.path) || mustSession(t, h.path).playStopped.Load() {
					t.Fatal("delayed stop overrode a newer start")
				}
				if hadViewer {
					raw, _ := app.playbackRegistry.Load(h.path)
					ps := raw.(*PlaybackState)
					ps.mu.RLock()
					left := ps.viewers.active(time.Now())
					ps.mu.RUnlock()
					if left != 0 {
						t.Fatal("delayed departure retained the earlier named viewer")
					}
				}
				earlyViewerEvent(t, "stop", "")
				if playbackConfirmed(h.path) {
					t.Fatal("newer stop did not end playback")
				}
			})
		}
	}
}

func TestEarlyPlexMappedEpisodeDelayedStart(t *testing.T) {
	for _, event := range []string{"play", "resume"} {
		for _, viewer := range []string{"", "independent"} {
			t.Run(event+"/"+viewer, func(t *testing.T) {
				n, _, _ := earlyPlexFixture(t)
				h := openColdScan(t, n)
				coldRelease = func(string) bool {
					coldRelease = func(string) bool { return false }
					earlyViewerEvent(t, "stop", "")
					return false
				}
				earlyViewerEvent(t, event, viewer)
				if playbackConfirmed(h.path) != (viewer != "") || mustSession(t, h.path).confirmed.Load() != (viewer != "") {
					t.Fatal("later anonymous stop must fence only the delayed anonymous start")
				}
				earlyViewerEvent(t, event, viewer)
				if !playbackConfirmed(h.path) {
					t.Fatal("stop blocked a later replay")
				}
			})
		}
	}
}

func TestEarlyPlexMappedEpisodeRestoredBeforeSession(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	path := n.vMeta.Path
	ps := &PlaybackState{Path: path, Hash: testHash, IsHealthy: true, restored: true}
	app.playbackRegistry.Store(path, ps)
	now := ttffNow
	t.Cleanup(func() { ttffNow = now })
	ttffNow = func() time.Time {
		ttffNow = now
		id, _ := tailFillTargets.Load(path)
		if _, active := sessions.Load(path); active || id != (tailFillTarget{testHash, 2, n.vMeta.Size}) {
			t.Fatal("missed the gap before session publication")
		}
		if rule := playRule(t, mappedEpisodeEvent("media.play", "/series/episode.mkv")); rule != ruleNone {
			t.Fatal("resolved file alone authorized a new confirmation")
		}
		earlyViewerEvent(t, "stop", "")
		return now()
	}
	openColdScan(t, n)
	if ps.GetStatus() || mustSession(t, path).confirmed.Load() || engine.readerCount() != 0 {
		t.Fatal("stop before session publication left restored playback active")
	}
}

func TestEarlyPlexMappedEpisodeRestoredDuringOpen(t *testing.T) {
	for _, event := range []string{"play", "stop"} {
		t.Run(event, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			path := n.vMeta.Path
			ps := &PlaybackState{Path: path, Hash: testHash, IsHealthy: true, restored: true}
			app.playbackRegistry.Store(path, ps)
			ctx := &openCallerContext{Context: fuse.NewContext(t.Context(), &fuse.Caller{Pid: 123}),
				afterRegister: func() {
					if !ps.restored || mustSession(t, path).opening.Load() == 0 {
						t.Fatal("missed session publication window")
					}
					earlyViewerEvent(t, event, "")
				}}
			fh, _, errno := n.Open(ctx, 0)
			if errno != 0 {
				t.Fatalf("Open = %v", errno)
			}
			t.Cleanup(func() { finishEarlyPlexOpen(t, fh.(*MkvHandle)) })
			if event == "stop" {
				if ps.GetStatus() || !mustSession(t, path).playStopped.Load() || engine.readerCount() != 0 {
					t.Fatal("restored stop missed the opening session")
				}
			} else if !ps.GetStatus() || ps.sessionStartedAt().IsZero() || ruleCounts()[rulePathMap] != 1 {
				t.Fatal("restored play missed the opening session")
			}
		})
	}
}

func TestEarlyPlexMappedEpisodeRestoredStopGuards(t *testing.T) {
	for _, conflict := range []string{"hash", "resolved file", "session", "handle", "new confirmation"} {
		t.Run(conflict, func(t *testing.T) {
			n, _, _ := earlyPlexFixture(t)
			path := n.vMeta.Path
			ps := &PlaybackState{Path: path, Hash: testHash, IsHealthy: true, restored: true}
			app.playbackRegistry.Store(path, ps)
			switch conflict {
			case "hash":
				ps.Hash = kaHashB
			case "resolved file":
				tailFillTargets.Store(path, tailFillTarget{testHash, 1, n.vMeta.Size})
				t.Cleanup(func() { tailFillTargets.Delete(path) })
			case "session":
				sessions.Store(path, &TTFFSession{path: path, hash: testHash, fileIndex: 1})
				t.Cleanup(func() { sessions.Delete(path) })
			case "handle":
				h := &MkvHandle{path: path}
				app.activeHandles.Store(h, true)
				t.Cleanup(func() { app.activeHandles.Delete(h) })
			case "new confirmation":
				ps.confirmWebhook(time.Now(), true, false)
			}
			postWebhook(t, mappedEpisodeEvent("media.stop", "/series/episode.mkv"))
			if !ps.GetStatus() {
				t.Fatal("restored stop ignored conflicting ownership")
			}
		})
	}
}
