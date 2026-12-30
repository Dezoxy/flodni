package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"flodni/internal/library"
	"flodni/internal/warmup"
)

func earlyPlexFixture(t *testing.T) (*VirtualMkvNode, *coldScanEngine, string) {
	t.Helper()
	n, engine := useColdScan(t, false, 2)
	resetSessionState(t)
	old := fileStates
	fileStates = newFileStateIndex(nil, 90)
	t.Cleanup(func() { fileStates = old })
	c := *gc()
	c.PumpOnOpen = false
	c.RefuseUnconfirmedReads = true
	c.PhysicalSourcePath = t.TempDir()
	c.FuseMountPath = t.TempDir()
	library := t.TempDir()
	c.PlexPathMap = map[string]string{"/series": library, "/virtual": c.FuseMountPath}
	globalConfig.Store(&c)
	rel := filepath.Join("tv", "Example_Show", "Season.01", filepath.Base(n.vMeta.Path))
	n.vMeta.Path = filepath.Join(c.PhysicalSourcePath, rel)
	n.vMeta.URL += "&play"
	if err := os.MkdirAll(filepath.Dir(n.vMeta.Path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.vMeta.Path, fmt.Appendf(nil, "%s\n%d\n", n.vMeta.URL, n.vMeta.Size), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(library, "episode.mkv")
	if err := os.Symlink(filepath.Join("/virtual", rel), link); err != nil {
		t.Fatal(err)
	}
	return n, engine, link
}

func TestEarlyPlexBeforeOpen(t *testing.T) {
	for _, event := range []string{"media.play", "media.resume"} {
		t.Run(event, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			marks, _, _ := useMarks(t, 7)
			path := n.vMeta.Path
			key := warmup.FileKey{Hash: testHash, FileIdx: 2}
			before := playbackStarts.Load()
			// Template senders such as Tautulli can quote the numeric fields.
			postWebhook(t, `{"event":"`+event+`","Metadata":{"librarySectionType":"show","parentIndex":"1","index":"5228","Media":[{"Part":[{"file":"/series/episode.mkv"}]}]}}`)
			if _, exists := app.playbackRegistry.Load(path); exists || engine.wakeCount() != 0 || fileStates.IsPlayed(key) || playbackStarts.Load() != before {
				t.Fatal("side effects before Open")
			}
			openColdScan(t, n)
			if !playbackConfirmed(path) || !sessionForRead(path).confirmed.Load() || engine.readerCount() != 1 {
				t.Fatal("early event did not confirm the opened torrent and start its pump")
			}
			if m, u := webhookCounts(); m != 0 || u != 1 || ruleCounts()[ruleNone] != 1 || refusalEnforced() || marks.matched.at.Load() == 0 {
				t.Fatal("wrong receipt count, freshness or refusal gate")
			}
			ps, _ := app.playbackRegistry.Load(path)
			if ps.(*PlaybackState).sessionStartedAt().IsZero() != (event == "media.resume") {
				t.Fatal("play and resume have distinct start semantics")
			}
			postWebhook(t, pmPayload("media.resume", "/series/episode.mkv", ""))
			if fileStates.IsPlayed(key) || playbackStarts.Load() != before+1 {
				t.Fatal("unexpected played mark or start count")
			}
		})
	}
}

func TestEarlyPlexAfterOpen(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	h := openColdScan(t, n)
	if playbackConfirmed(h.path) || engine.readerCount() != 0 {
		t.Fatal("scan started playback")
	}
	if rule := playRule(t, pmPayload("media.play", "/series/episode.mkv", "")); rule != rulePathMap || !playbackConfirmed(h.path) || !refusalEnforced() {
		t.Fatal("normal mapped match changed")
	}
	if len(app.earlyPlex.pending) != 0 {
		t.Fatal("normal match left a pending event")
	}
}

func TestEarlyPlexRequiresExactLiveTarget(t *testing.T) {
	for _, scenario := range []string{"stop", "ambiguous stop", "remapped stop", "expired", "removed", "changed link", "remapped library", "replaced stub", "new hash", "new index", "new size", "different path", "different resolved index", "failed open", "cold release"} {
		t.Run(scenario, func(t *testing.T) {
			n, engine, link := earlyPlexFixture(t)
			path := n.vMeta.Path
			before := playbackStarts.Load()
			postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
			switch scenario {
			case "stop":
				postWebhook(t, pmPayload("media.stop", "/series/episode.mkv", ""))
			case "ambiguous stop":
				postWebhook(t, pmPayloadFiles("media.stop", "/series/a.mkv", "/series/b.mkv"))
			case "remapped stop":
				other := filepath.Join(filepath.Dir(path), "Example_Show_S01E02_01234567.mkv")
				if err := os.Link(path, other); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(link, link+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join("/virtual/tv/Example_Show/Season.01", filepath.Base(other)), link); err != nil {
					t.Fatal(err)
				}
				postWebhook(t, pmPayload("media.stop", "/series/episode.mkv", ""))
				if err := os.Rename(link+".old", link); err != nil {
					t.Fatal(err)
				}
			case "expired":
				app.earlyPlex.pending[path].received = time.Now().Add(-earlyPlexLifetime)
			case "removed":
				forceCloseVirtualFile(path)
			case "changed link":
				if err := os.Rename(link, link+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("/virtual/tv/other.mkv", link); err != nil {
					t.Fatal(err)
				}
			case "remapped library":
				c := *gc()
				c.PlexPathMap = map[string]string{"/series": t.TempDir(), "/virtual": c.FuseMountPath}
				target, err := os.Readlink(link)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(c.PlexPathMap["/series"], "episode.mkv")); err != nil {
					t.Fatal(err)
				}
				globalConfig.Store(&c)
			case "replaced stub", "new hash", "new index", "new size":
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				url, size := n.vMeta.URL, n.vMeta.Size
				if scenario == "new hash" {
					url = strings.Replace(url, testHash, strings.Repeat("b", 40), 1)
				}
				if scenario == "new index" {
					url = strings.Replace(url, "index=2", "index=1", 1)
				}
				if scenario == "new size" {
					size++
				}
				if err := os.WriteFile(path, fmt.Appendf(nil, "%s\n%d\n", url, size), 0600); err != nil {
					t.Fatal(err)
				}
			case "different path":
				n.vMeta.Path = filepath.Join(gc().PhysicalSourcePath, "tv", "alias", filepath.Base(path))
			case "different resolved index":
				useEngineFiles(t, []library.TorrentFile{{Index: 1, Path: "example.mkv", Length: n.vMeta.Size}})
			case "failed open":
				n.wake = func(context.Context, string, int) error { return context.Canceled }
				if _, _, errno := n.Open(t.Context(), 0); errno == 0 {
					t.Fatal("synthetic wake should fail")
				}
				n.wake = nil
			case "cold release":
				coldRelease = func(string) bool { return true }
			}
			h := openColdScan(t, n)
			if playbackConfirmed(h.path) || engine.readerCount() != 0 || playbackStarts.Load() != before || fileStates.IsPlayed(warmup.FileKey{Hash: testHash, FileIdx: 2}) {
				t.Fatal("unverified early event confirmed a file")
			}
		})
	}
}

func TestEarlyPlexRejectsUntrustedParts(t *testing.T) {
	for _, scenario := range []string{"wrong section", "wrong hash suffix", "wrong layout", "relative", "traversal", "direct", "unmapped", "multiple parts", "multiple versions", "non-link", "symlink parent", "stub symlink", "stub parent", "oversized", "duplicate index", "outside", "usenet", "cold policy"} {
		t.Run(scenario, func(t *testing.T) {
			n, _, link := earlyPlexFixture(t)
			file := "/series/episode.mkv"
			path := n.vMeta.Path
			switch scenario {
			case "wrong hash suffix", "wrong layout":
				rel := filepath.Join("tv", "Example_Show", "Season.01", "Example_Show_S01E01_abcdefab.mkv")
				if scenario == "wrong layout" {
					rel = filepath.Join("tv", filepath.Base(path))
				}
				if err := os.Link(path, filepath.Join(gc().PhysicalSourcePath, rel)); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join("/virtual", rel), filepath.Join(filepath.Dir(link), "other.mkv")); err != nil {
					t.Fatal(err)
				}
				file = "/series/other.mkv"
			case "relative":
				file = "series/episode.mkv"
			case "traversal":
				file = "/series/x/../episode.mkv"
			case "direct":
				file, _ = os.Readlink(link)
			case "unmapped":
				file = link
			case "non-link":
				if err := os.Rename(link, link+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(link, []byte("video"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink parent":
				if err := os.Symlink(".", filepath.Join(filepath.Dir(link), "alias")); err != nil {
					t.Fatal(err)
				}
				file = "/series/alias/episode.mkv"
			case "stub parent":
				dir := filepath.Dir(path)
				if err := os.Rename(dir, dir+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Base(dir)+".old", dir); err != nil {
					t.Fatal(err)
				}
			case "stub symlink":
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Base(path)+".old", path); err != nil {
					t.Fatal(err)
				}
			case "oversized", "duplicate index":
				extra := "&index=1"
				if scenario == "oversized" {
					extra = strings.Repeat("x", 65536)
				}
				if err := os.WriteFile(path, fmt.Appendf(nil, "%s%s\n%d\n", n.vMeta.URL, extra, n.vMeta.Size), 0600); err != nil {
					t.Fatal(err)
				}
			case "outside", "usenet":
				if err := os.Rename(link, link+".old"); err != nil {
					t.Fatal(err)
				}
				target := path
				if scenario == "usenet" {
					target = "/virtual/usenet/example.mkv"
				}
				if err := os.Symlink(target, link); err != nil {
					t.Fatal(err)
				}
			case "cold policy":
				coldRelease = func(string) bool { return true }
			}
			payload := pmPayload("media.play", file, "")
			if scenario == "wrong section" {
				payload = strings.Replace(payload, `"librarySectionType":"show"`, `"librarySectionType":"movie"`, 1)
			}
			if scenario == "multiple parts" {
				payload = pmPayloadFiles("media.play", file, file)
			}
			if scenario == "multiple versions" {
				payload = strings.Replace(payload, `"Media":[`, `"Media":[{"Part":[]},`, 1)
			}
			postWebhook(t, payload)
			if len(app.earlyPlex.pending) != 0 || playbackConfirmed(path) {
				t.Fatal("invalid notification parked")
			}
		})
	}
}

func TestEarlyPlexResolutionRace(t *testing.T) {
	for _, scenario := range []string{"open during lookup", "stop during lookup", "stop during recheck", "removal during recheck", "cancel during recheck", "release during lookup", "match during lookup", "cancel during lookup", "cancel before publication",
		"proactive stop during recheck", "proactive cancel during recheck", "proactive removal during recheck"} {
		t.Run(scenario, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			if strings.HasPrefix(scenario, "proactive ") {
				cfg := *gc()
				cfg.PumpOnOpen = true
				globalConfig.Store(&cfg)
				scenario = strings.TrimPrefix(scenario, "proactive ")
			}
			// Block the policy lookup, after the physical identity has been read.
			before := playbackStarts.Load()
			var calls atomic.Int32
			entered, resume := make(chan struct{}), make(chan struct{})
			at := int32(1)
			if strings.Contains(scenario, "recheck") {
				at = 3 // 1 resolves the notification, 2 checks the Open policy.
			}
			coldRelease = func(string) bool {
				if calls.Add(1) == at {
					close(entered)
					<-resume
				}
				return false
			}
			if at == 3 {
				postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if at == 3 {
					fh, _, errno := n.Open(ctx, 0)
					if errno != 0 {
						if ctx.Err() == nil {
							t.Error("Open failed")
						}
					} else {
						finishEarlyPlexOpen(t, fh.(*MkvHandle))
					}
					return
				}
				req := httptest.NewRequest(http.MethodPost, "/plex/webhook", strings.NewReader(pmPayload("media.play", "/series/episode.mkv", "")))
				req.Header.Set("Content-Type", "application/json")
				req = req.WithContext(ctx)
				handlePlexWebhook(httptest.NewRecorder(), req)
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(resume)
				<-done
				t.Fatal("no lookup")
			}
			switch scenario {
			case "open during lookup":
				openColdScan(t, n)
			case "stop during lookup", "stop during recheck":
				postWebhook(t, pmPayload("media.stop", "/series/episode.mkv", ""))
			case "cancel during recheck", "cancel during lookup":
				cancel()
			case "cancel before publication":
				openCtx, cancelOpen := context.WithCancel(t.Context())
				defer cancelOpen()
				prev := engineFileList
				engineFileList = func(hash string) []library.TorrentFile { cancelOpen(); return prev(hash) }
				fh, _, errno := n.Open(openCtx, 0)
				engineFileList = prev
				if errno == 0 {
					h := fh.(*MkvHandle)
					t.Cleanup(func() {
						_ = h.Release(t.Context())
						if val, ok := app.priorityTimers.LoadAndDelete(h.path); ok {
							val.(interface{ Stop() bool }).Stop()
						}
						tailFillTargets.Delete(h.path)
						forgetPathFiles(h.path)
					})
				}
			case "release during lookup":
				h := openColdScan(t, n)
				_ = h.Release(t.Context())
				openColdScan(t, n)
			case "match during lookup":
				openColdScan(t, n)
				postWebhook(t, pmPayload("media.resume", "/series/episode.mkv", ""))
			case "removal during recheck":
				forceCloseVirtualFile(n.vMeta.Path)
			}
			close(resume)
			<-done
			if scenario == "stop during lookup" || scenario == "cancel during lookup" {
				openColdScan(t, n)
			}
			want := scenario == "open during lookup"
			if playbackConfirmed(n.vMeta.Path) != (want || scenario == "match during lookup") || (engine.readerCount() != 0) != want {
				t.Fatal("wrong race result")
			}
			if scenario == "match during lookup" && playbackStarts.Load() != before+1 {
				t.Fatal("duplicate start")
			}
		})
	}
}

func TestEarlyPlexBoundedAndScopedStop(t *testing.T) {
	n, _, link := earlyPlexFixture(t)
	postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
	first := app.earlyPlex.pending[n.vMeta.Path]
	postWebhook(t, pmPayload("media.resume", "/series/episode.mkv", ""))
	if first != app.earlyPlex.pending[n.vMeta.Path] {
		t.Fatal("duplicate extended start deadline")
	}
	for i := 1; i <= earlyPlexLimit; i++ {
		name := fmt.Sprintf("series%d.mkv", i)
		rel := filepath.Join("tv", fmt.Sprintf("Example_Show (%d)", 1900+i), "Season.01", filepath.Base(n.vMeta.Path))
		other := filepath.Join(gc().PhysicalSourcePath, rel)
		if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(n.vMeta.Path, other); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("/virtual", rel), filepath.Join(filepath.Dir(link), name)); err != nil {
			t.Fatal(err)
		}
		postWebhook(t, pmPayload("media.play", "/series/"+name, ""))
	}
	if len(app.earlyPlex.pending) != earlyPlexLimit {
		t.Fatal("wrong pending limit")
	}
	postWebhook(t, pmPayload("media.stop", "/series/series1.mkv", ""))
	if len(app.earlyPlex.pending) != earlyPlexLimit-1 {
		t.Fatal("unrelated viewers lost")
	}
	h := openColdScan(t, n)
	if !playbackConfirmed(h.path) {
		t.Fatal("unrelated stop invalidated original start")
	}
}

func TestEarlyPlexReleaseAfterClaim(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	h := openColdScan(t, n)
	claimed := make(chan struct{})
	app.earlyPlex.pending = map[string]*earlyPlexStart{h.path: {received: time.Now(), done: claimed}}
	finished := make(chan struct{})
	go func() { _ = h.Release(t.Context()); close(finished) }()
	waitUntil(t, "release latch", func() bool { return h.released.Load() })
	_, live := sessions.Load(h.path)
	close(claimed)
	<-finished
	if !live {
		t.Fatal("Release closed the session during confirmation")
	}
}

func TestEarlyPlexOpenDoesNotWaitForPersistence(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	marks, _, _ := useMarks(t, 7)
	postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
	store := newFakeMarkStore()
	store.block = make(chan struct{})
	marks.attach(store)
	fileStates.warmMu.Lock()
	unblock := sync.OnceFunc(func() { fileStates.warmMu.Unlock(); close(store.block) })
	defer unblock()
	guard := time.AfterFunc(2*time.Second, unblock)
	h := openColdScan(t, n)
	if !guard.Stop() {
		t.Error("recovery waited for persistence")
	}
	unblock()
	marks.waitPersist()
	if !playbackConfirmed(h.path) || store.count() != 1 || fileStates.PlayRecorded() {
		t.Error("wrong confirmation or persistence")
	}
}

func TestEarlyPlexSingleTransition(t *testing.T) {
	var state PlaybackState
	received := time.Now()
	start, owners := make(chan struct{}), make(chan bool, 2)
	for _, early := range []bool{false, true} {
		go func() { <-start; owners <- state.confirmWebhook(received, true, early) }()
	}
	close(start)
	if (<-owners) == (<-owners) {
		t.Fatal("there must be exactly one owner of a start")
	}
	state.SetHealthy(false)
	if state.confirmWebhook(received, true, true) || state.GetStatus() {
		t.Fatal("delayed start overwrote stop")
	}
}

func TestEarlyPlexOfferPrecedesStore(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	m, _, _ := useMarks(t, 7)
	store := newFakeMarkStore()
	store.block = make(chan struct{})
	m.attach(store)
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/plex/webhook", strings.NewReader(pmPayload("media.play", "/series/episode.mkv", "")))
		req.Header.Set("Content-Type", "application/json")
		handlePlexWebhook(httptest.NewRecorder(), req)
	}()
	defer func() { close(store.block); <-done }()
	waitUntil(t, "offer ahead of hourly database write", func() bool {
		app.earlyPlex.mu.Lock()
		defer app.earlyPlex.mu.Unlock()
		return app.earlyPlex.pending[n.vMeta.Path] != nil
	})
	if m.unmatched.at.Load() == 0 {
		t.Fatal("missing unmatched receipt")
	}
	h := openColdScan(t, n)
	if !playbackConfirmed(h.path) || m.matched.at.Load() == 0 {
		t.Fatal("missing matched timestamp")
	}
}

func TestEarlyPlexOrdinaryProactiveReopen(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	cfg := *gc()
	cfg.PumpOnOpen = true
	globalConfig.Store(&cfg)
	prev := stateDB
	stateDB = testStore(t, filepath.Join(t.TempDir(), "state.db"))
	t.Cleanup(func() { stateDB = prev })
	path := n.vMeta.Path
	const saved = 64 * mb
	savePlaybackStateToDB(&PlaybackState{Path: path, Hash: testHash, LastSeekOff: saved, IsStopped: true})
	app.playbackRegistry.Store(path, &PlaybackState{Path: path, Hash: testHash, IsStopped: true})
	h := openColdScan(t, n)
	if engine.readerCount() != 1 || playbackConfirmed(h.path) {
		t.Fatal("ordinary proactive reopen changed")
	}
	waitUntil(t, "ordinary pump read", func() bool { return len(engine.readers[0].readCalls()) > 0 })
	if engine.readers[0].readCalls()[0].off != saved {
		t.Fatal("ordinary reopen lost its database resume position")
	}
}

func TestEarlyPlexPumpWithoutSQLite(t *testing.T) {
	for _, proactive := range []bool{false, true} {
		t.Run(fmt.Sprintf("pump_on_open=%t", proactive), func(t *testing.T) {
			testEarlyPlexPumpWithoutSQLite(t, proactive)
		})
	}
}

func testEarlyPlexPumpWithoutSQLite(t *testing.T, proactive bool) {
	for _, scenario := range []string{"no position", "usable RAM", "poisoned RAM"} {
		t.Run(scenario, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			cfg := *gc()
			cfg.PumpOnOpen = proactive
			globalConfig.Store(&cfg)
			before := playbackStarts.Load()
			postWebhook(t, pmPayload("media.resume", "/series/episode.mkv", ""))
			var pos int64
			switch scenario {
			case "usable RAM":
				pos = 64 * mb
			case "poisoned RAM":
				pos = n.vMeta.Size - 1
			}
			ps := &PlaybackState{Path: n.vMeta.Path, Hash: testHash, LastSeekOff: pos}
			app.playbackRegistry.Store(n.vMeta.Path, ps)
			db := testStore(t, filepath.Join(t.TempDir(), "state.db"))
			prev := stateDB
			stateDB = db
			t.Cleanup(func() { stateDB = prev })
			conn, err := db.SQL().Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			closeConn := sync.OnceFunc(func() { _ = conn.Close() })
			defer closeConn()
			guard := time.AfterFunc(2*time.Second, closeConn)
			h := openColdScan(t, n)
			if !playbackConfirmed(h.path) || playbackStarts.Load() != before+1 || engine.readerCount() != 1 {
				t.Fatal("expected one confirmation and one pump")
			}
			waitUntil(t, "first pump read", func() bool { return len(engine.readers[0].readCalls()) > 0 })
			if scenario == "usable RAM" && engine.readers[0].readCalls()[0].off != pos {
				t.Error("valid resume anchor lost")
			}
			_ = h.Release(t.Context())
			if !guard.Stop() || db.SQL().Stats().WaitCount != 0 {
				t.Error("recovered start or Release waited for SQL")
			}
			closeConn()
			postWebhook(t, pmPayload("media.stop", "/series/episode.mkv", ""))
			waitUntil(t, "stop to return slot", func() bool { return !h.hasSlot.Load() })
			rec, err := db.LoadPlaybackStateByPath(h.path)
			if err != nil || rec == nil || rec.IsHealthy || !rec.IsStopped || scenario == "poisoned RAM" && rec.LastSeekOff != 0 {
				t.Fatal("stop state not preserved")
			}
		})
	}
}

func TestEarlyPlexFirstRealReadCorrectsPump(t *testing.T) {
	for _, timing := range []string{"before header", "after header", "after tail probe"} {
		t.Run(timing, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			first, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			reader := &fakeReader{readFn: func(i int, p []byte, off int64) (int, error) {
				if i == 0 {
					close(first)
					<-release
				}
				fillPattern(p, off)
				return len(p), nil
			}}
			engine.newRead = func() *fakeReader { return reader }
			defer resume()
			var h *MkvHandle
			switch timing {
			case "before header":
				postWebhook(t, pmPayload("media.resume", "/series/episode.mkv", ""))
				h = openColdScan(t, n)
			case "after header":
				h = openDuringEarlyPlexLookup(t, n, 0)
			case "after tail probe":
				h = openDuringEarlyPlexLookup(t, n, n.vMeta.Size-8*mb)
			}
			select {
			case <-first:
			case <-time.After(2 * time.Second):
				t.Fatal("no pump")
			}
			const landing = 32 * mb // Inside the usual jump threshold.
			if timing == "before header" {
				readColdScan(t, h, 0, 4096)
			}
			if h.resumeFollow.Load() != 0 {
				t.Fatal("header invented a resume position")
			}
			readColdScan(t, h, landing, 4096)
			if got := h.pumpState.resumeTarget.Load(); got != landing {
				t.Fatalf("real read did not correct pump, target %d", got)
			}
			// A real demand read can have filled its whole chunk already.
			want := landing
			if chunk := raCache.ChunkSize(h.path); raCache.Covered(h.path, landing, landing+chunk-1) {
				want += chunk
			}
			resume()
			waitUntil(t, "corrected pump read", func() bool { return len(reader.readCalls()) > 1 })
			if off := reader.readCalls()[1].off; off != want {
				t.Fatalf("second pump read at %d, want %d", off, want)
			}
		})
	}
}

func TestEarlyPlexMatchDuringResolution(t *testing.T) {
	for _, same := range []bool{false, true} {
		t.Run(fmt.Sprintf("same_file=%t", same), func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			path := n.vMeta.Path
			other := filepath.Join(filepath.Dir(path), library.EpisodeFilename("Example_Show", 1, 2, library.HashPrefix(testHash)))
			if same {
				other = path
			}
			before := playbackStarts.Load()
			duringEarlyPlexLookup(t, func() {
				// A normal match can see a registered file before its handle
				// is published. Only the matching file supersedes a start.
				app.playbackRegistry.Store(other, &PlaybackState{Path: other, Hash: testHash, OpenedAt: time.Now()})
				postWebhook(t, pmPayload("media.play", filepath.Base(other), ""))
				if !playbackConfirmed(other) {
					t.Fatal("normal match failed")
				}
			})
			if parked := app.earlyPlex.pending[path] != nil; parked == same {
				t.Fatalf("delayed start parked=%t, same file=%t", parked, same)
			}
			h := openColdScan(t, n)
			wantStarts := before + 2
			if same {
				wantStarts--
			}
			if !playbackConfirmed(h.path) || playbackStarts.Load() != wantStarts || engine.readerCount() != 1 {
				t.Fatal("wrong recovery or duplicate start")
			}
		})
	}
}

// Let Open and the initial read finish while the webhook is still resolving.
func openDuringEarlyPlexLookup(t *testing.T, n *VirtualMkvNode, off int64) *MkvHandle {
	t.Helper()
	var h *MkvHandle
	duringEarlyPlexLookup(t, func() {
		h = openColdScan(t, n)
		readColdScan(t, h, off, 4096)
	})
	return h
}

func duringEarlyPlexLookup(t *testing.T, f func()) {
	t.Helper()
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	coldRelease = func(string) bool {
		if calls.Add(1) == 1 {
			close(entered)
			<-resume
		}
		return false
	}
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/plex/webhook", strings.NewReader(pmPayload("media.resume", "/series/episode.mkv", "")))
		req.Header.Set("Content-Type", "application/json")
		handlePlexWebhook(httptest.NewRecorder(), req)
	}()
	defer func() { close(resume); <-done }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("no lookup")
	}
	f()
}

func TestEarlyPlexPreservesExistingPosition(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	const landing = 32 * mb
	h := openDuringEarlyPlexLookup(t, n, landing)
	if h.pumpState == nil || h.pumpState.resumeTarget.Load() != 0 || h.followOff() != landing {
		t.Fatal("delayed confirmation replaced a live position")
	}
}

func TestEarlyPlexJoiningAnExistingPump(t *testing.T) {
	engine := useEngineReadPath(t)
	h, pump := pumpHandle("/test/existing.mkv", 300*mb)
	h.lastOff = 0
	pump.playerOff = 80 * mb
	pump.reader = &fakeReader{}
	app.activePumps.Store(h.path, pump)
	t.Cleanup(func() { app.activePumps.Delete(h.path) })
	t.Cleanup(h.uncountOpen)
	h.startPumpWithResume(testHash, 2, false)
	if h.pumpState != pump || h.isPrimaryHandle.Load() || pump.resumeTarget.Load() != 0 || pump.playerOff != 80*mb || engine.readerCount() != 0 {
		t.Fatal("late join changed an existing pump")
	}
}

func TestEarlyPlexMovieWithSharedMountPath(t *testing.T) {
	n, _, link := earlyPlexFixture(t)
	c := *gc()
	c.PlexPathMap = map[string]string{"/film": filepath.Dir(link)}
	globalConfig.Store(&c)
	rel := filepath.Join("movies", "Example_1080p_"+library.HashSuffix(testHash)+".mkv")
	path := filepath.Join(c.PhysicalSourcePath, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(n.vMeta.Path, path); err != nil {
		t.Fatal(err)
	}
	n.vMeta.Path = path
	if err := os.Symlink(filepath.Join(c.FuseMountPath, rel), filepath.Join(filepath.Dir(link), "movie.mkv")); err != nil {
		t.Fatal(err)
	}
	postWebhook(t, `{"event":"media.play","Metadata":{"librarySectionType":"movie","Media":[{"Part":[{"file":"/film/movie.mkv"}]}]}}`)
	h := openColdScan(t, n)
	if !playbackConfirmed(h.path) {
		t.Fatal("shared mount movie was not confirmed")
	}
}

// Hold the ordinary startup in its database fallback before letting the
// resolver discover the handle. The resolver must neither join that wait
// nor start a second reader.
func TestEarlyPlexOrdinaryStartupOwnsSQLiteWait(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	cfg := *gc()
	cfg.PumpOnOpen = true
	globalConfig.Store(&cfg)
	prev := stateDB
	db := testStore(t, filepath.Join(t.TempDir(), "state.db"))
	stateDB = db
	t.Cleanup(func() { stateDB = prev })
	conn, err := db.SQL().Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	unblock := sync.OnceFunc(func() { _ = conn.Close() })
	defer unblock()
	guard := time.AfterFunc(3*time.Second, unblock)
	opened := make(chan *MkvHandle, 1)
	duringEarlyPlexLookup(t, func() {
		go func() {
			fh, _, _ := n.Open(t.Context(), 0)
			h, _ := fh.(*MkvHandle)
			opened <- h
		}()
		waitUntil(t, "ordinary startup waiting on SQL", func() bool { return db.SQL().Stats().WaitCount != 0 })
	})
	if !playbackConfirmed(n.vMeta.Path) || engine.readerCount() != 1 {
		t.Error("wrong confirmation or duplicate startup")
	}
	// Teardown must also finish before the database connection returns.
	forceCloseVirtualFile(n.vMeta.Path)
	if !guard.Stop() {
		t.Error("early confirmation or removal inherited the ordinary startup's database wait")
	}
	if _, ok := app.activePumps.Load(n.vMeta.Path); ok {
		t.Error("removal left the pump registered")
	}
	unblock()
	h := <-opened
	if h == nil {
		t.Fatal("Open failed")
	}
	postWebhook(t, pmPayload("media.stop", "/series/episode.mkv", ""))
	finishEarlyPlexOpen(t, h)
}

func finishEarlyPlexOpen(t *testing.T, h *MkvHandle) {
	t.Helper()
	if v, ok := app.activePumps.Load(h.path); ok {
		v.(*NativePumpState).cancel()
	}
	waitUntil(t, "pump to release slot", func() bool { return !h.hasSlot.Load() })
	_ = h.Release(t.Context())
	if v, ok := app.priorityTimers.LoadAndDelete(h.path); ok {
		v.(interface{ Stop() bool }).Stop()
	}
	tailFillTargets.Delete(h.path)
	forgetPathFiles(h.path)
}

func TestEarlyPlexTeardownBeforePumpPublication(t *testing.T) {
	for _, scenario := range []string{"stop", "removal"} {
		t.Run(scenario, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			cfg := *gc()
			cfg.PumpOnOpen = true
			globalConfig.Store(&cfg)
			entered, resume := make(chan struct{}), make(chan struct{})
			reader := &fakeReader{}
			engine.newRead = func() *fakeReader { close(entered); <-resume; return reader }
			opened := make(chan *MkvHandle, 1)
			go func() {
				fh, _, _ := n.Open(t.Context(), 0)
				h, _ := fh.(*MkvHandle)
				opened <- h
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(resume)
				t.Fatal("no proactive startup")
			}
			if scenario == "stop" {
				postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
				postWebhook(t, pmPayload("media.stop", "/series/episode.mkv", ""))
			} else {
				forceCloseVirtualFile(n.vMeta.Path)
				// Unlink discards the original Open's file association.
				forgetPathFiles(n.vMeta.Path)
			}
			close(resume)
			h := <-opened
			if h == nil {
				t.Fatal("Open failed")
			}
			defer finishEarlyPlexOpen(t, h)
			if _, registered := openPathFiles.Load(pathFile{h.path, testHash, 2}); scenario == "removal" && registered {
				t.Error("rejected startup restored the removed file association")
			}
			if _, live := app.activePumps.Load(h.path); live || h.hasSlot.Load() || globalOpenTracker.IsPathOpen(h.path) || len(reader.readCalls()) > 0 || reader.closes.Load() != 1 {
				t.Fatal("ordinary startup published a pump or leaked a reader after teardown")
			}
		})
	}
}

func TestEarlyPlexStaleReadCannotReplacePump(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	old := openColdScan(t, n)
	postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
	forceCloseVirtualFile(old.path)
	// The replacement already owns the only pump for this path.
	replacement := &NativePumpState{path: old.path, reader: &fakeReader{}, refCount: 1, cancel: func() {}}
	masterDataSemaphore <- struct{}{}
	app.activePumps.Store(old.path, replacement)
	defer func() { app.activePumps.CompareAndDelete(old.path, replacement); <-masterDataSemaphore }()
	_, _ = old.Read(t.Context(), make([]byte, mb), 32*mb)
	registered, _ := app.activePumps.Load(old.path)
	if registered != replacement || replacement.refCount != 1 || engine.readerCount() != 0 || old.hasSlot.Load() || len(masterDataSemaphore) != 1 {
		t.Error("a rejected attachment created a reader or displaced the replacement")
	}
}

func TestEarlyPlexTeardownDuringReadUpgrade(t *testing.T) {
	for _, scenario := range []string{"stop", "removal"} {
		t.Run(scenario, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			h := openColdScan(t, n)
			postWebhook(t, pmPayload("media.play", "/series/episode.mkv", ""))
			entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			reader := &fakeReader{}
			engine.newRead = func() *fakeReader { close(entered); <-resume; return reader }
			go func() { defer close(done); _, _ = h.Read(t.Context(), make([]byte, mb), 32*mb) }()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(resume)
				<-done
				t.Fatal("no read upgrade")
			}
			if scenario == "stop" {
				postWebhook(t, pmPayload("media.stop", "/series/episode.mkv", ""))
			} else {
				forceCloseVirtualFile(h.path)
			}
			close(resume)
			<-done
			if _, live := app.activePumps.Load(h.path); live || h.hasSlot.Load() || len(masterDataSemaphore) != 0 || globalOpenTracker.IsPathOpen(h.path) || len(reader.readCalls()) > 0 || reader.closes.Load() != 1 {
				t.Error("read upgrade published a pump or leaked a reader after teardown")
			}
		})
	}
}

func earlyViewerEvent(t *testing.T, event, uuid string) {
	t.Helper()
	payload := pmPayload("media."+event, "/series/episode.mkv", "")
	postWebhook(t, strings.Replace(payload, "{", fmt.Sprintf(`{"Player":{"uuid":%q},`, uuid), 1))
}

func TestEarlyPlexDistinctOwners(t *testing.T) {
	for _, beforeOpen := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop_before_open=%t", beforeOpen), func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			before := playbackStarts.Load()
			earlyViewerEvent(t, "play", "a")
			earlyViewerEvent(t, "play", "b")
			earlyViewerEvent(t, "resume", "b")
			if beforeOpen {
				earlyViewerEvent(t, "stop", "a")
				earlyViewerEvent(t, "stop", "a")
			}
			h := openColdScan(t, n)
			t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
			if !playbackConfirmed(h.path) || engine.readerCount() != 1 || playbackStarts.Load() != before+1 {
				t.Fatal("expected one recovered start and one pump")
			}
			if m, u := webhookCounts(); m != 0 || u != 3 || ruleCounts()[ruleNone] != 3 || refusalEnforced() {
				t.Fatal("incorrect receipt counts or refusal gate")
			}
			for range 2 {
				earlyViewerEvent(t, "stop", "a")
				if !playbackConfirmed(h.path) {
					t.Fatal("first viewer stopped second viewer")
				}
			}
			earlyViewerEvent(t, "stop", "b")
			if playbackConfirmed(h.path) {
				t.Fatal("last stop left stale owner")
			}
		})
	}
}

func TestEarlyPlexViewerBoundsAndOrder(t *testing.T) {
	n, _, _ := earlyPlexFixture(t)
	start := time.Now().Add(-time.Second)
	at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
	offer := func(viewer uint64, i int, play bool) {
		app.earlyPlex.offer(t.Context(), "/series/episode.mkv", "show", at(i), play, viewer)
	}
	offer(2, 2, true)
	offer(1, 1, true) // Earlier receipt finished resolving second.
	offer(2, 4, false)
	offer(2, 3, true)
	p := app.earlyPlex.pending[n.vMeta.Path]
	if !p.received.Equal(at(1)) || !p.latest.Equal(at(4)) || !p.played.Equal(at(3)) || len(p.viewers.receipts) != 2 {
		t.Fatal("duplicate changed deadline, count or receipt order")
	}
	app.earlyPlex.stop(t.Context(), []string{"/series/episode.mkv"}, "show", at(3), 2)
	h := openColdScan(t, n)
	raw, _ := app.playbackRegistry.Load(h.path)
	ps := raw.(*PlaybackState)
	if !ps.multipleViewers() || !ps.sessionStartedAt().Equal(at(3)) {
		t.Fatal("delayed stop overrode newer resume or changed play timestamp")
	}
}

func TestEarlyPlexViewerLimit(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	for i := range 2 * maxViewerEvidence {
		earlyViewerEvent(t, "play", fmt.Sprint(i))
		earlyViewerEvent(t, "resume", fmt.Sprint(i))
	}
	p := app.earlyPlex.pending[n.vMeta.Path]
	if len(p.viewers.receipts) != maxViewerEvidence || len(p.first) != maxViewerEvidence {
		t.Fatal("wrong pending owner limit")
	}
	p.received = time.Now().Add(-earlyPlexLifetime)
	h := openColdScan(t, n)
	if playbackConfirmed(h.path) || engine.readerCount() != 0 {
		t.Fatal("later receipts extended deadline")
	}
}

func TestEarlyPlexUnprovenOwners(t *testing.T) {
	for _, name := range []string{"anonymous stop", "ambiguous stop", "wrong section", "ambiguous basename", "different link"} {
		t.Run(name, func(t *testing.T) {
			n, engine, link := earlyPlexFixture(t)
			before := playbackStarts.Load()
			earlyViewerEvent(t, "play", "a")
			if name == "different link" {
				target, err := os.Readlink(link)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(filepath.Dir(link), "alias.mkv")); err != nil {
					t.Fatal(err)
				}
				payload := pmPayload("media.play", "/series/alias.mkv", "")
				postWebhook(t, strings.Replace(payload, "{", `{"Player":{"uuid":"b"},`, 1))
				earlyViewerEvent(t, "stop", "a")
			} else {
				earlyViewerEvent(t, "play", "b")
				switch name {
				case "anonymous stop":
					earlyViewerEvent(t, "stop", "")
				case "ambiguous stop":
					postWebhook(t, pmPayloadFiles("media.stop", "/series/episode.mkv", "/series/other.mkv"))
				case "wrong section":
					payload := pmPayload("media.stop", "/series/episode.mkv", "")
					payload = strings.Replace(payload, `"show"`, `"movie"`, 1)
					postWebhook(t, strings.Replace(payload, "{", `{"Player":{"uuid":"a"},`, 1))
				case "ambiguous basename":
					other := filepath.Join(t.TempDir(), filepath.Base(n.vMeta.Path))
					app.playbackRegistry.Store(other, &PlaybackState{Path: other, Hash: testHash})
				}
			}
			h := openColdScan(t, n)
			if playbackConfirmed(h.path) || engine.readerCount() != 0 || playbackStarts.Load() != before {
				t.Fatal("unproven owners triggered recovery")
			}
		})
	}
}

func TestEarlyPlexLateOwnerAfterOpen(t *testing.T) {
	for _, ordinary := range []bool{false, true} {
		t.Run(fmt.Sprintf("ordinary=%t", ordinary), func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			before := playbackStarts.Load()
			received := time.Now()
			if !ordinary {
				earlyViewerEvent(t, "play", "a")
			}
			h := openColdScan(t, n)
			t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
			if ordinary {
				earlyViewerEvent(t, "play", "a")
			}
			readers := engine.readerCount()
			// A second player's mapped lookup completes after the first
			// confirmation, with a receipt predating this handle.
			app.earlyPlex.offer(t.Context(), "/series/episode.mkv", "show", received, true, viewerID("b"))
			if playbackStarts.Load() != before+1 || len(app.earlyPlex.pending) != 0 || engine.readerCount() != readers {
				t.Fatal("late owner duplicated startup or left pending")
			}
			earlyViewerEvent(t, "stop", "a")
			if !playbackConfirmed(h.path) {
				t.Fatal("late owner lost")
			}
			earlyViewerEvent(t, "stop", "b")
			if playbackConfirmed(h.path) {
				t.Fatal("stale owner survived final stop")
			}
			app.earlyPlex.offer(t.Context(), "/series/episode.mkv", "show", received, true, viewerID("c"))
			if playbackConfirmed(h.path) || len(app.earlyPlex.pending) != 0 {
				t.Fatal("late lookup undid stop")
			}
		})
	}
}

func TestEarlyPlexOwnerDuringRecheck(t *testing.T) {
	for _, name := range []string{"stop", "ordinary", "ordinary then stop", "ordinary then pending stop",
		"ordinary stop with later receipt", "ordinary stop with duplicate", "pending stop with duplicate", "pending stop with later receipt"} {
		t.Run(name, func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			before := playbackStarts.Load()
			leaves, stays := "b", "a"
			if strings.Contains(name, "pending stop") {
				leaves, stays = "a", "b"
			}
			earlyViewerEvent(t, "play", "a")
			if name == "stop" {
				earlyViewerEvent(t, "play", "b")
			}
			// Inject the event after handle publication, during the
			// physical recheck and before the handoff commits.
			var calls atomic.Int32
			coldRelease = func(string) bool {
				if calls.Add(1) == 2 {
					if strings.HasSuffix(name, "with later receipt") {
						app.earlyPlex.offer(t.Context(), "/series/episode.mkv", "show", time.Now(), true, viewerID("c"))
					} else if strings.HasSuffix(name, "with duplicate") {
						app.earlyPlex.offer(t.Context(), "/series/episode.mkv", "show", time.Now(), true, viewerID("a"))
					}
					if name != "stop" {
						earlyViewerEvent(t, "play", "b")
					}
					if name != "ordinary" {
						earlyViewerEvent(t, "stop", leaves)
					}
				}
				return false
			}
			h := openColdScan(t, n)
			t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
			if calls.Load() < 2 || !playbackConfirmed(h.path) || engine.readerCount() != 1 || playbackStarts.Load() != before+1 {
				t.Fatal("lost pending owner or duplicate transition")
			}
			earlyViewerEvent(t, "stop", leaves)
			if !playbackConfirmed(h.path) {
				t.Fatal("stop removed surviving player")
			}
			earlyViewerEvent(t, "stop", stays)
			if playbackConfirmed(h.path) {
				t.Fatal("last stop lost")
			}
		})
	}
}

func TestEarlyPlexDelayedStopDuringRecheck(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	before := playbackStarts.Load()
	// Receive the stop before the play, but delay parsing until Open
	// has published its handle and started rechecking the mapped link.
	entered, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	payload := pmPayload("media.stop", "/series/episode.mkv", "")
	body := &delayedPlayerBody{
		Reader: strings.NewReader(strings.Replace(payload, "{", `{"Player":{"uuid":"a"},`, 1)),
		before: func() { close(entered); <-resume },
	}
	req := httptest.NewRequest(http.MethodPost, "/plex/webhook", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	go func() { defer close(done); handlePlexWebhook(rec, req) }()
	finishStop := sync.OnceFunc(func() { close(resume); <-done })
	defer finishStop()
	select {
	case <-entered:
	case <-done:
		t.Fatal("stop did not reach body parsing")
	}
	earlyViewerEvent(t, "play", "a")
	var calls atomic.Int32
	coldRelease = func(string) bool {
		if calls.Add(1) == 2 {
			finishStop()
		}
		return false
	}
	h := openColdScan(t, n)
	t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
	if calls.Load() < 2 || rec.Code != http.StatusOK || !playbackConfirmed(h.path) || engine.readerCount() != 1 || playbackStarts.Load() != before+1 {
		t.Fatal("older stop suppressed the newer pending play")
	}
	earlyViewerEvent(t, "stop", "a")
	if playbackConfirmed(h.path) {
		t.Fatal("newer stop left a stale owner")
	}
}

func TestEarlyPlexStoppedReceiptsCannotStart(t *testing.T) {
	for _, viewer := range []uint64{0, viewerID("b")} {
		t.Run(fmt.Sprintf("anonymous=%t", viewer == 0), func(t *testing.T) {
			n, engine, _ := earlyPlexFixture(t)
			before := playbackStarts.Load()
			const file = "/series/episode.mkv"
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			e := &app.earlyPlex
			e.offer(t.Context(), file, "show", at(1), true, viewerID("b"))
			e.offer(t.Context(), file, "show", at(3), true, viewerID("a"))
			e.stop(t.Context(), []string{file}, "show", at(4), viewerID("a"))
			e.stop(t.Context(), []string{file}, "show", at(2), viewer)
			h := openColdScan(t, n)
			if playbackConfirmed(h.path) || engine.readerCount() != 0 || playbackStarts.Load() != before || len(e.pending) != 0 {
				t.Fatal("two stopped receipts triggered a recovery")
			}
		})
	}
}

func TestEarlyPlexSameOwnerStopsDuringRecheck(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	earlyViewerEvent(t, "play", "a")
	var calls atomic.Int32
	coldRelease = func(string) bool {
		if calls.Add(1) == 2 {
			earlyViewerEvent(t, "play", "a")
			earlyViewerEvent(t, "stop", "a")
		}
		return false
	}
	h := openColdScan(t, n)
	if calls.Load() < 2 || playbackConfirmed(h.path) || engine.readerCount() != 0 {
		t.Fatal("same player's ordinary stop mistaken for a duplicate")
	}
}

func TestEarlyPlexNewerAnonymousResume(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	const file = "/series/episode.mkv"
	start := time.Now().Add(-time.Second)
	e := &app.earlyPlex
	e.offer(t.Context(), file, "show", start, true, viewerID("a"))
	e.offer(t.Context(), file, "show", start.Add(2*time.Millisecond), false, 0)
	e.stop(t.Context(), []string{file}, "show", start.Add(time.Millisecond), viewerID("a"))
	h := openColdScan(t, n)
	if !playbackConfirmed(h.path) || engine.readerCount() != 1 {
		t.Fatal("delayed stop discarded a newer anonymous resume")
	}
}

func TestEarlyPlexPendingStopFencesDelayedPlay(t *testing.T) {
	n, engine, _ := earlyPlexFixture(t)
	earlyViewerEvent(t, "play", "a")
	before := playbackStarts.Load()
	var calls atomic.Int32
	coldRelease = func(string) bool {
		if calls.Add(1) == 2 {
			// X starts parsing after Open publishes the handle. Its stop
			// completes before X can confirm, while A awaits revalidation.
			payload := pmPayload("media.play", "/series/episode.mkv", "")
			body := &delayedPlayerBody{
				Reader: strings.NewReader(strings.Replace(payload, "{", `{"Player":{"uuid":"x"},`, 1)),
				before: func() { earlyViewerEvent(t, "stop", "x") },
			}
			req := httptest.NewRequest(http.MethodPost, "/plex/webhook", body)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handlePlexWebhook(rec, req)
			if rec.Code != http.StatusOK || playbackConfirmed(n.vMeta.Path) {
				t.Error("delayed X play bypassed its pending stop")
			}
		}
		return false
	}
	h := openColdScan(t, n)
	t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
	if calls.Load() < 2 || !playbackConfirmed(h.path) || playbackStarts.Load() != before+1 || engine.readerCount() != 1 {
		t.Error("A did not start its own pump exactly once")
	}
	earlyViewerEvent(t, "stop", "a")
	if _, pumping := app.activePumps.Load(h.path); pumping || playbackConfirmed(h.path) {
		t.Fatal("X remained after A stopped")
	}
}

func TestEarlyPlexReceiptAfterOpen(t *testing.T) {
	for _, during := range []bool{false, true} {
		for _, late := range []string{"a", "b", ""} {
			t.Run(fmt.Sprintf("during_recheck=%t/late=%s", during, late), func(t *testing.T) {
				n, engine, _ := earlyPlexFixture(t)
				e := &app.earlyPlex
				const file = "/series/episode.mkv"
				before := playbackStarts.Load()
				var h *MkvHandle
				var first time.Time
				if during {
					first = time.Now()
					e.offer(t.Context(), file, "show", first, true, viewerID("a"))
					var calls atomic.Int32
					coldRelease = func(string) bool {
						if calls.Add(1) == 2 {
							e.offer(t.Context(), file, "show", time.Now(), true, viewerID(late))
						}
						return false
					}
					h = openColdScan(t, n)
				} else {
					h = openColdScan(t, n)
					first = h.openedAt.Add(-time.Millisecond)
					// Both lookups parked before the handle was visible. The
					// earlier receipt finishes resolving second.
					e.offer(t.Context(), file, "show", time.Now(), true, viewerID(late))
					e.offer(t.Context(), file, "show", first, true, viewerID("a"))
				}
				t.Cleanup(func() { finishEarlyPlexOpen(t, h) })
				raw, _ := app.playbackRegistry.Load(h.path)
				ps := raw.(*PlaybackState)
				if !ps.GetStatus() || ps.multipleViewers() || !ps.sessionStartedAt().Equal(first) ||
					!ps.redialAfter.Equal(first) || engine.readerCount() != 1 || playbackStarts.Load() != before+1 {
					t.Fatal("Open did not recover exactly the earlier play")
				}
				earlyViewerEvent(t, "stop", "a")
				if playbackConfirmed(h.path) {
					t.Fatal("a later receipt claimed the earlier Open")
				}
			})
		}
	}
}

func TestEarlyPlexSurvivingReceiptBeforeOpen(t *testing.T) {
	for _, id := range []uint64{0, 1} {
		t.Run(fmt.Sprintf("viewer=%d/stop_after_duplicate", id), func(t *testing.T) {
			n, _, _ := earlyPlexFixture(t)
			start := time.Now().Add(-time.Second)
			at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
			const file = "/series/episode.mkv"
			e := &app.earlyPlex
			e.offer(t.Context(), file, "show", at(1), false, id)
			e.offer(t.Context(), file, "show", at(3), true, id)
			e.offer(t.Context(), file, "show", at(5), true, id)
			e.stop(t.Context(), []string{file}, "show", at(2), id)
			p := e.pending[n.vMeta.Path]
			if p == nil || !p.received.Equal(at(1)) || p.forOpen(at(2)) != nil {
				t.Fatal("delayed stop lost the deadline or revived an earlier resume")
			}
			q := p.forOpen(at(4))
			if q == nil || !q.latest.Equal(at(3)) || !q.played.Equal(at(3)) {
				t.Fatal("delayed stop discarded the first surviving play")
			}
		})
		for _, play := range []bool{false, true} {
			t.Run(fmt.Sprintf("viewer=%d/play=%t", id, play), func(t *testing.T) {
				n, _, _ := earlyPlexFixture(t)
				start := time.Now().Add(-time.Second)
				at := func(i int) time.Time { return start.Add(time.Duration(i) * time.Millisecond) }
				const file = "/series/episode.mkv"
				e := &app.earlyPlex
				e.offer(t.Context(), file, "show", at(1), true, id)
				e.offer(t.Context(), file, "show", at(3), play, id)
				e.stop(t.Context(), []string{file}, "show", at(2), id)
				e.offer(t.Context(), file, "show", at(5), true, id)
				p := e.pending[n.vMeta.Path]
				if p == nil || !p.received.Equal(at(1)) || p.forOpen(at(2)) != nil {
					t.Fatal("delayed stop lost the deadline or revived an earlier play")
				}
				q := p.forOpen(at(4))
				if q == nil || !q.latest.Equal(at(3)) || q.played.IsZero() == play || play && !q.played.Equal(at(3)) {
					t.Fatal("later duplicate displaced the surviving receipt")
				}
			})
		}
	}
}
