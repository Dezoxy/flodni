package library

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func probeBody(hash, path string) string {
	return fmt.Sprintf(`{"hash":%q,"fuse_path":%q}`, hash, path)
}

func postProbe(ctx context.Context, m *Manager, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/library/probe", strings.NewReader(body))
	rec := httptest.NewRecorder()
	NewHandler(m).Probe(rec, r)
	return rec
}

func probeFixture(t *testing.T, hash, path string) *Manager {
	t.Helper()
	e := newCharEnv(t)
	e.m.cfg.TokenSet = func() bool { return true }
	if err := WriteStub(filepath.Join(e.tv, path), e.m.streamURL(hash, 2), 80<<20, hash, ""); err != nil {
		t.Fatal(err)
	}
	return e.m
}

func TestProbeUsesOnlyTheMatchingStub(t *testing.T) {
	m := probeFixture(t, charOtherHash, "Example/file.mkv")
	m.cfg.Probe = func(ctx context.Context, it Item) ProbeResult {
		if it.Hash != charOtherHash || it.FileIndex != 2 || it.Size != 80<<20 || it.FusePath != "tv/Example/file.mkv" {
			t.Errorf("wrong target %+v", it)
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 75*time.Second {
			t.Error("missing or excessive deadline")
		}
		return ProbeResult{Outcome: "served", Reason: "verified"}
	}
	rec := postProbe(t.Context(), m, probeBody(strings.ToUpper(charOtherHash), "tv/Example/file.mkv"))
	var got map[string]string
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &got) != nil || len(got) != 3 ||
		got["hash"] != charOtherHash || got["outcome"] != "served" || got["reason"] != "verified" {
		t.Fatalf("status %d, response %s", rec.Code, rec.Body)
	}
}

func TestProbeRejectsUnsafeInputBeforeEngineAccess(t *testing.T) {
	m := probeFixture(t, charOtherHash, "Example/file.mkv")
	good := probeBody(charOtherHash, "tv/Example/file.mkv")
	if got := postProbe(t.Context(), m, good).Code; got != 503 {
		t.Fatalf("disabled probe status %d", got)
	}
	m.cfg.Probe = func(context.Context, Item) ProbeResult { t.Fatal("probe went to the engine"); return ProbeResult{} }
	m.cfg.TokenSet = func() bool { return false }
	if got := postProbe(t.Context(), m, good).Code; got != 403 {
		t.Fatalf("open control port status %d", got)
	}
	m.cfg.TokenSet = func() bool { return true }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := postProbe(ctx, m, good).Code; got != 408 {
		t.Fatalf("cancelled status %d", got)
	}
	rec := httptest.NewRecorder()
	NewHandler(m).Probe(rec, httptest.NewRequest(http.MethodGet, "/api/library/probe", nil))
	if rec.Code != 405 {
		t.Fatalf("GET status %d", rec.Code)
	}
	for _, body := range []string{
		"null", good + "{}", good + strings.Repeat(" ", 8192),
		strings.Replace(good, "{", `{"offset":100,`, 1),
		strings.Replace(good, "{", `{"hash":"duplicate",`, 1),
		probeBody(charOtherHash[:8], "tv/Example/file.mkv"),
		probeBody(charThirdHash, "tv/Example/file.mkv"),
		probeBody(charOtherHash, "tv/Example/nope.mkv"),
		probeBody(charOtherHash, "tv/../tv/Example/file.mkv"),
		probeBody(charOtherHash, "tv/Example//file.mkv"),
		probeBody(charOtherHash, filepath.Join(m.cfg.TVDir, "Example", "file.mkv")),
		probeBody(charOtherHash, "https://example.test/tv/Example/file.mkv"),
	} {
		rec := postProbe(t.Context(), m, body)
		if rec.Code/100 != 4 || strings.Contains(rec.Body.String(), "Example") {
			t.Errorf("bad request status %d or input echoed: %s", rec.Code, rec.Body)
		}
	}
	for alias, target := range map[string]string{"link.mkv": "Example/file.mkv", "alias": "Example"} {
		if err := os.Symlink(target, filepath.Join(m.cfg.TVDir, alias)); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"tv/link.mkv", "tv/alias/file.mkv"} {
		if got := postProbe(t.Context(), m, probeBody(charOtherHash, path)).Code; got/100 != 4 {
			t.Errorf("symlink status %d", got)
		}
	}
	for _, bad := range []string{"invalid", m.streamURL(charOtherHash, 0) + "\n83886080", m.streamURL(charOtherHash, 1) + "\n0"} {
		if err := os.WriteFile(filepath.Join(m.cfg.TVDir, "Example", "file.mkv"), []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if got := postProbe(t.Context(), m, good).Code; got/100 != 4 {
			t.Errorf("invalid stub status %d", got)
		}
	}
}

func TestProbeLimitsAcrossRequestsAndCancelsOnRemoval(t *testing.T) {
	m := probeFixture(t, charOtherHash, "one.mkv")
	if err := WriteStub(filepath.Join(m.cfg.TVDir, "other.mkv"), m.streamURL(charOtherHash, 3), 80<<20, charOtherHash, ""); err != nil {
		t.Fatal(err)
	}
	hashes := []string{charOtherHash, charPackHash, charThirdHash, strings.Repeat("d", 40)}
	paths := []string{"one.mkv", "two.mkv", "three.mkv", "four.mkv"}
	for i, path := range paths {
		if err := WriteStub(filepath.Join(m.cfg.TVDir, path), m.streamURL(hashes[i], 2), 80<<20, hashes[i], ""); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan string, 3)
	release := make(chan struct{})
	defer close(release)
	m.cfg.Probe = func(ctx context.Context, it Item) ProbeResult {
		entered <- it.Hash
		select {
		case <-ctx.Done():
			return ProbeResult{Outcome: "inconclusive", Reason: "cancelled"}
		case <-release:
			return ProbeResult{Outcome: "served", Reason: "verified"}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	post := func(i int) int { return postProbe(ctx, m, probeBody(hashes[i], "tv/"+paths[i])).Code }
	finished := make(chan int, 3)
	for i := range 3 {
		go func() { finished <- post(i) }()
		select {
		case h := <-entered:
			if h != hashes[i] {
				t.Fatalf("unexpected probe %s", h)
			}
		case <-ctx.Done():
			t.Fatal("probe not admitted")
		}
		if got := post(i); got != 429 {
			t.Fatalf("duplicate hash status %d", got)
		}
		if i == 0 && postProbe(ctx, m, probeBody(charOtherHash, "tv/other.mkv")).Code != 429 {
			t.Fatal("two probes admitted for different files in the same torrent")
		}
	}
	if got := post(3); got != 429 {
		t.Fatalf("fourth probe status %d", got)
	}
	if _, err := m.Remove(ctx, RemoveRequest{Path: filepath.Join(m.cfg.TVDir, "one.mkv")}); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-finished:
		if code != 408 || ctx.Err() != nil {
			t.Fatalf("remove should cancel just the affected probe, status %d, ctx %v", code, ctx.Err())
		}
	case <-ctx.Done():
		t.Fatal("remove failed to cancel active probe")
	}
	if got := post(0); got != 404 {
		t.Fatalf("removed title status %d", got)
	}
	cancel()
	for range 2 {
		<-finished
	}
}

func TestProbeCancelledBeforeRemovalThroughDirectoryAlias(t *testing.T) {
	m := probeFixture(t, charOtherHash, "Show/one.mkv")
	show := filepath.Join(m.cfg.TVDir, "Show")
	rmMkdir(t, m.cfg.MoviesDir)
	rmLink(t, show, filepath.Join(m.cfg.MoviesDir, "alias"))
	// The configured TV root can itself be reached through a symlink.
	root := filepath.Join(t.TempDir(), "root")
	rmLink(t, filepath.Dir(m.cfg.TVDir), root)
	m.cfg.TVDir = filepath.Join(root, "tv")

	entered := make(chan struct{})
	stopped := make(chan struct{})
	m.cfg.Probe = func(ctx context.Context, it Item) ProbeResult {
		close(entered)
		<-ctx.Done()
		if st, err := readStub(filepath.Join(show, "one.mkv")); err != nil || st.Hash != it.Hash {
			t.Error("stub removed before probe finished")
		}
		close(stopped)
		return ProbeResult{Outcome: "inconclusive", Reason: "cancelled"}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finished := make(chan int, 1)
	go func() { finished <- postProbe(ctx, m, probeBody(charOtherHash, "tv/Show/one.mkv")).Code }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("probe not admitted")
	}
	if _, err := m.Remove(ctx, RemoveRequest{Path: "movies/alias/one.mkv"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Error("removal through an alias did not wait for the probe")
		cancel()
	}
	if got := <-finished; got != 408 || ctx.Err() != nil {
		t.Fatalf("probe status %d, ctx %v", got, ctx.Err())
	}
}

func TestProbePanicReleasesAdmission(t *testing.T) {
	m := probeFixture(t, charOtherHash, "one.mkv")
	body := probeBody(charOtherHash, "tv/one.mkv")
	m.cfg.Probe = func(context.Context, Item) ProbeResult { panic("probe failed") }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("did not reach probe")
			}
		}()
		postProbe(t.Context(), m, body)
	}()
	m.cfg.Probe = func(context.Context, Item) ProbeResult { return ProbeResult{Outcome: "served", Reason: "verified"} }
	if got := postProbe(t.Context(), m, body).Code; got != 200 {
		t.Fatalf("panic left the stub busy, status %d", got)
	}
}

func TestProbeCancelledBeforeReplacingStub(t *testing.T) {
	m := newCharEnv(t).m
	m.cfg.TokenSet = func() bool { return true }
	path := filepath.Join(m.cfg.MoviesDir, "one.mkv")
	if err := m.writeStub(path, m.streamURL(charOtherHash, 2), 80<<20, charOtherHash, ""); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	m.cfg.Probe = func(ctx context.Context, it Item) ProbeResult {
		close(entered)
		<-ctx.Done()
		if st, err := readStub(path); err != nil || st.Hash != it.Hash {
			t.Error("stub changed before probe finished")
		}
		return ProbeResult{Outcome: "inconclusive", Reason: "cancelled"}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	finished := make(chan int, 1)
	go func() { finished <- postProbe(ctx, m, probeBody(charOtherHash, "movies/one.mkv")).Code }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("probe not admitted")
	}
	if err := m.writeStub(path, m.streamURL(charThirdHash, 4), 80<<20, charThirdHash, ""); err != nil {
		t.Fatal(err)
	}
	if got := <-finished; got != 408 || ctx.Err() != nil {
		t.Fatalf("replacement did not cancel the probe, status %d, ctx %v", got, ctx.Err())
	}
	if got := postProbe(ctx, m, probeBody(charOtherHash, "movies/one.mkv")).Code; got != 409 {
		t.Fatalf("old hash after replacement status %d", got)
	}
}

func TestProbeAcceptsShortFiledEpisodesOnlyUnderConfiguredTVRoot(t *testing.T) {
	e := newCharEnv(t)
	e.m.cfg.TokenSet = func() bool { return true }
	e.m.cfg.TVDir = filepath.Join(t.TempDir(), "series")
	const size = 5 << 20
	name := EpisodeFilename("Example Show", 8, 1, charOtherHash[:8])
	rel := filepath.Join("Example_Show (2001)", "Season.08", name)
	for _, dir := range []string{e.m.cfg.TVDir, e.m.cfg.MoviesDir} {
		if err := WriteStub(filepath.Join(dir, rel), e.m.streamURL(charOtherHash, 1), size, charOtherHash, ""); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	e.m.cfg.Probe = func(_ context.Context, item Item) ProbeResult {
		calls++
		if item.Hash != charOtherHash || item.Size != size || item.FileIndex != 1 {
			t.Errorf("unexpected item %+v", item)
		}
		return ProbeResult{Outcome: "served", Reason: "verified"}
	}
	for name, status := range map[string]int{"series": http.StatusOK, filepath.Base(e.m.cfg.MoviesDir): http.StatusConflict} {
		rec := postProbe(t.Context(), e.m, probeBody(charOtherHash, filepath.ToSlash(filepath.Join(name, rel))))
		if rec.Code != status {
			t.Errorf("probe of %s status = %d, want %d", name, rec.Code, status)
		}
	}
	if calls != 1 {
		t.Errorf("engine calls = %d, want 1", calls)
	}
}
