package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"flodni/internal/config"
	"flodni/internal/library"
	"flodni/internal/metadb"
	"flodni/internal/promtext"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
)

func TestColdPolicySkipsLargeAddBeforeQueueBookkeeping(t *testing.T) {
	withConfig(t, func(c *config.Config) { c.WarmOnAdd, c.WarmupDir = true, "/cache" })
	oldCold := coldRelease
	coldRelease = func(hash string) bool { return strings.EqualFold(hash, "pack") }
	t.Cleanup(func() { coldRelease = oldCold })
	x := warmIndex(t)
	spy := spyWarmer(t, x)
	files := make([]library.AddedFile, 5228)
	for i := range files {
		files[i] = library.AddedFile{FileIndex: i + 1, Size: 1024}
	}
	before := warmPolicySkips[warmer.Trigger].Load()
	onLibraryAdded("PACK", files)
	if got := warmPolicySkips[warmer.Trigger].Load() - before; got != 5228 {
		t.Errorf("cold skips = %d, want all 5228", got)
	}
	for i := range files {
		if w, _ := x.CatchupFact(fk("pack", i+1)); w.queuedAt != 0 {
			t.Fatalf("cold file %d had a queue mark", i+1)
		}
	}
	onLibraryAdded("ordinary", files[:1])
	waitFor(t, "the normal fill", func() bool { return spy.n() > 0 })
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.reqs) != 1 || spy.reqs[0].Key.Hash != "ordinary" {
		t.Fatalf("unexpected warm requests: %v", spy.reqs)
	}
}

type warmPolicyLibraryEngine struct {
	library.GoStorm
	remove func(string)
}

func (warmPolicyLibraryEngine) AddTorrent(_ context.Context, magnet, _ string) (string, error) {
	return library.HashFromMagnet(magnet), nil
}

func (warmPolicyLibraryEngine) GetTorrentInfo(_ context.Context, hash string, _ int) (*library.TorrentStats, error) {
	return &library.TorrentStats{Hash: hash, FileStats: []library.FileStat{
		{ID: 1, Path: "Series/Series.EP1.mkv", Length: 1 << 30},
		{ID: 2, Path: "Series/Series.EP2.mkv", Length: 1 << 30},
	}}, nil
}

func (e warmPolicyLibraryEngine) RemoveTorrent(_ context.Context, hash string) error {
	e.remove(hash)
	return nil
}

func TestColdPolicyLibraryAPIRoundTripAndDaemonHooks(t *testing.T) {
	const coldHash = "cccccccccccccccccccccccccccccccccccccccc"
	const normalHash = "dddddddddddddddddddddddddddddddddddddddd"
	withConfig(t, func(c *config.Config) { c.WarmOnAdd, c.WarmupDir = true, "/cache" })
	x := warmIndex(t)
	spy := spyWarmer(t, x)
	dbPath := filepath.Join(t.TempDir(), "state.db")
	movies, tv := t.TempDir(), t.TempDir()
	prev := warmPolicies.Load()
	var db *metadb.DB
	t.Cleanup(func() {
		warmPolicies.Store(prev)
		warmWorkMu.Lock()
		delete(warmWorkByHash, coldHash)
		delete(warmWorkByHash, normalHash)
		warmWorkMu.Unlock()
		if db != nil {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		}
	})
	var mux *http.ServeMux
	open := func() {
		t.Helper()
		var err error
		db, err = metadb.New(dbPath, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		policies, err := library.LoadWarmPolicies(db, warmPolicyChanged)
		if err != nil {
			t.Fatal(err)
		}
		warmPolicies.Store(policies)
		m := library.New(library.Config{MoviesDir: movies, TVDir: tv,
			WarmPolicies: policies, Registry: db, Logger: slog.New(slog.DiscardHandler),
			GoStorm: warmPolicyLibraryEngine{remove: onHashRemoved(addWarmer, x)}, GoStormURL: "http://engine", OnAdded: onLibraryAdded})
		if err := m.InitializeWarmPolicies(); err != nil {
			t.Fatal(err)
		}
		h := library.NewHandler(m)
		mux = http.NewServeMux()
		mux.HandleFunc("/api/library/add", h.Add)
		mux.HandleFunc("/api/library/policy", h.Policy)
		mux.HandleFunc("/api/library/remove", h.Remove)
	}
	request := func(route, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, route, strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s: %d %s", route, rec.Code, rec.Body.String())
		}
		return rec
	}
	readColdMetric := func(want string) {
		t.Helper()
		var w promtext.Writer
		collectWarmPolicyProm(&w)
		if !strings.Contains(string(w.Bytes()), "flodni_warm_policy_cold_files "+want+"\n") {
			t.Fatalf("unexpected policy metric:\n%s", w.Bytes())
		}
	}
	open()
	coldAdd := fmt.Sprintf(`{"type":"tv","hash":%q,"title":"Series","season":1,"episode_numbering":"absolute","warm_policy":"cold"}`, coldHash)
	rec := request("/api/library/add", coldAdd, http.StatusCreated)
	var added library.AddResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &added); err != nil || len(added.Files) != 2 {
		t.Fatalf("cold add = %+v, %v", added, err)
	}
	for _, f := range added.Files {
		if w, _ := x.CatchupFact(fk(coldHash, f.FileIndex)); w.queuedAt != 0 {
			t.Fatalf("cold file %d has a queue mark", f.FileIndex)
		}
	}
	readColdMetric("2")
	normalAdd := fmt.Sprintf(`{"type":"movie","hash":%q,"title":"Example","warm_policy":"normal"}`, normalHash)
	request("/api/library/add", normalAdd, http.StatusCreated)
	waitFor(t, "the normal fill", func() bool { return spy.n() > 0 })
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	open()
	readColdMetric("2")
	if !warmContextBlocked(backgroundWarmContext(coldHash)) {
		t.Fatal("restart lost the cold override")
	}
	update := func(hash, policy string) {
		request("/api/library/policy", fmt.Sprintf(`{"hash":%q,"warm_policy":%q}`, hash, policy), http.StatusOK)
	}
	stale := backgroundWarmContext(normalHash)
	update(normalHash, library.WarmCold)
	if !warmContextBlocked(stale) {
		t.Fatal("cold update left an eligible context")
	}
	readColdMetric("3")
	update(normalHash, library.WarmNormal)
	update(coldHash, library.WarmNormal)
	if !warmContextBlocked(stale) || warmContextBlocked(backgroundWarmContext(normalHash)) ||
		warmContextBlocked(backgroundWarmContext(coldHash)) {
		t.Fatal("normal update revived stale work or blocked new work")
	}
	readColdMetric("0")
	beforeRemove := backgroundWarmContext(normalHash)
	request("/api/library/remove", fmt.Sprintf(`{"hash":%q}`, normalHash), http.StatusOK)
	if context.Cause(beforeRemove) != warmup.ErrWarmWorkRemoved {
		t.Fatal("removal didn't invalidate the release context")
	}
	warmWorkMu.Lock()
	_, tracked := warmWorkByHash[normalHash]
	warmWorkMu.Unlock()
	if tracked {
		t.Fatal("the removed release stayed in the work context map")
	}
	beforeColdRemove := backgroundWarmContext(coldHash)
	update(coldHash, library.WarmCold)
	request("/api/library/remove", fmt.Sprintf(`{"hash":%q}`, coldHash), http.StatusOK)
	if coldRelease(coldHash) || !warmup.PolicyCancelled(beforeColdRemove) {
		t.Fatal("removing the cold release either kept its override or revived stale work")
	}
	readColdMetric("0")
	request("/api/library/add", normalAdd, http.StatusCreated)
	waitFor(t, "the refiled ordinary release to warm", func() bool { return spy.n() >= 2 })
	request("/api/library/add", coldAdd, http.StatusCreated)
	readColdMetric("2")
	update(coldHash, library.WarmNormal)
	if spy.n() != 2 || addWarmer.Stats().QueueFiles != 0 {
		t.Fatal("refiling cold and then choosing normal started a warm by itself")
	}
	if !warmup.PolicyCancelled(beforeColdRemove) {
		t.Fatal("refiling the release revived a cancelled generation")
	}
	if n := addWarmer.AddCatchup(coldHash, []warmer.File{{Index: 1, Size: 1 << 30}}); n != 1 {
		t.Fatalf("catch-up admitted %d files of the refiled release after switching to normal", n)
	}
	waitFor(t, "the catch-up room check", func() bool { return spy.n() >= 3 })
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if len(spy.reqs) != 3 || spy.reqs[0].Key.Hash != normalHash || spy.reqs[1].Key.Hash != normalHash ||
		spy.reqs[2].Key.Hash != coldHash || spy.reqs[2].Trigger != warmer.TriggerCatchup {
		t.Fatalf("unexpected warm requests: %v", spy.reqs)
	}
}

func TestColdPolicySkipsCatchupFactsAndRewarmForMixedLibrary(t *testing.T) {
	e := newCatchupEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.c.warmContext = func(hash string) context.Context {
		if hash == "cold" {
			return ctx
		}
		return nil
	}
	e.items = []library.Item{stub("cold", 1, 200), stub("cold", 2, 200), stub("normal", 1, 100)}
	e.c.facts = func(k warmup.FileKey) (fileWarm, bool) {
		if k.Hash == "cold" {
			t.Errorf("catch-up read state for a cold file: %v", k)
			return fileWarm{readability: readFailed, failedAttempts: catchupMaxFailed}, true
		}
		return fileWarm{}, false
	}
	e.c.complete = func(k warmup.FileKey) bool {
		if k.Hash == "cold" {
			t.Errorf("catch-up queried cache for a cold file: %v", k)
		}
		return false
	}
	e.c.runPass()
	if got := fmt.Sprint(e.tg.feeds()); got != "[normal/1]" {
		t.Fatalf("catch-up fed %s", got)
	}
	if got := e.gauge.get(); got[statePending] != 1 || got[stateGaveUp]+got[stateEvicted] != 0 {
		t.Fatalf("catch-up gauge included the cold pack: %v", got)
	}
}

func TestColdPolicyLargePackCatchupRechecksGroupOnceWhenNormalAgain(t *testing.T) {
	e := newCatchupEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e.c.warmContext = func(string) context.Context { return ctx }
	const files = 5228
	for i := 1; i <= files; i++ {
		e.items = append(e.items, stub("pack", i, 100))
	}
	e.c.runPass()
	if got := e.tg.feeds(); len(got) != 0 {
		t.Fatalf("fed %d cold releases", len(got))
	}
	ctx = context.Background()
	read := 0
	e.c.facts = func(warmup.FileKey) (fileWarm, bool) {
		read++
		return fileWarm{}, false
	}
	e.c.runPass()
	if got := e.tg.feeds(); len(got) != 1 || read != 3*files {
		t.Fatalf("release feeds=%d facts=%d, want one feed and one check per file in each phase", len(got), read)
	}
}

func TestColdPolicyBlocksBothNextEpisodeSidesBeforeRoomCheck(t *testing.T) {
	for _, cold := range []string{hashA, hashB} {
		t.Run(cold[:1], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			e := newNextEnv(ep("Show", 1, 1, hashA, 1), ep("Show", 1, 2, hashB, 1))
			e.enabled = true
			e.n.warmContext = func(hash string) context.Context {
				if hash == cold {
					return ctx
				}
				return nil
			}
			e.n.room = func(warmup.FileKey, int64) (bool, error) {
				t.Error("ran the room check for a cold next episode")
				return false, nil
			}
			e.n.onConfirmedPlay(fk(hashA, 1))
			if len(e.adds) != 0 || e.count(nextError) != 0 {
				t.Fatalf("next episode recorded invalid results: %v", e.adds)
			}
			if cold == hashA && e.listed != 0 {
				t.Fatal("listed the library before skipping a cold source")
			}
		})
	}
}
