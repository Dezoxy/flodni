package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDashboardQualification(t *testing.T) {
	// Stop all four Core responses after the first chunk. Only viewer
	// cancellation should free them before the test ends.
	release := make(chan struct{})
	defer close(release)
	started, canceled := make(chan struct{}, 4), make(chan struct{}, 4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lab := startQualification(t, func(w http.ResponseWriter, r *http.Request, n int64, body []byte) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body[:1])
		w.(http.Flusher).Flush()
		if n <= 4 {
			started <- struct{}{}
			select {
			case <-r.Context().Done():
				canceled <- struct{}{}
			case <-release: // Unblock cleanup if cancellation did not propagate.
			}
			return
		}
		// The stream has no Content-Length. Pad a valid response to
		// exactly 256 KiB, then send one additional byte on the next call.
		_, _ = w.Write(body[1:])
		_, _ = w.Write(bytes.Repeat([]byte(" "), (256<<10)-len(body)+int(n-5)))
	})

	check := func(path string, status int, rows int) {
		t.Helper()
		result := lab.fetch(t.Context(), path)
		if result.err != nil || result.status != status || !result.private {
			t.Fatalf("unexpected %s response, status %d", path, result.status)
		}
		if status == 502 && string(result.body) != "Source unavailable\n" {
			t.Fatal("gateway returned noncanonical error")
		}
		if rows == 0 {
			return
		}
		var payload struct {
			Sessions []json.RawMessage `json:"sessions"`
			Jobs     []json.RawMessage `json:"jobs"`
		}
		if json.Unmarshal(result.body, &payload) != nil ||
			(path == "/api/core" && (len(payload.Sessions) != rows || payload.Jobs != nil)) ||
			(path == "/api/bridge" && (len(payload.Jobs) != rows || payload.Sessions != nil)) ||
			bytes.Contains(result.body, []byte("canary")) ||
			bytes.Count(result.body, []byte(`"title":"Hidden title"`)) != 1 {
			t.Fatal("full snapshot missing expected rows or redaction")
		}
	}

	check("/api/version", 200, 0)
	check("/api/core?extra", 404, 0)
	lab.expect(t, 0, 0)
	results := make(chan qualificationResponse, 4)
	for range 4 {
		go func() { results <- lab.fetch(ctx, "/api/core") }()
	}
	for range 4 {
		select {
		case <-started:
		case <-results:
			t.Fatal("Core returned before streaming all four responses")
		case <-time.After(10 * time.Second):
			t.Fatal("no progress starting Core streams")
		}
	}
	check("/api/core", 502, 0)
	check("/api/bridge", 200, 200)
	check("/api/version", 200, 0)
	lab.expect(t, 4, 1)
	cutoff := time.After(2 * time.Second)
	cancel()
	for range 4 {
		select {
		case result := <-results:
			if !errors.Is(result.err, context.Canceled) {
				t.Fatal("viewer cancellation did not interrupt the HTTP request")
			}
		case <-cutoff:
			t.Fatal("viewer requests did not cancel before the shared deadline")
		}
		select {
		case <-canceled:
		case <-cutoff:
			t.Fatal("cancellation failed to reach the blocked source")
		}
	}

	// A source can see the connection close just before Dashboard returns
	// from its handler and releases the slot.
	lab.handlers.Wait()
	check("/api/core", 200, 64)
	check("/api/core", 502, 0)
	check("/api/bridge", 200, 200)
	check("/healthz", 200, 0)
	lab.expect(t, 6, 2)
}

type qualificationResponse struct {
	body    []byte
	status  int
	private bool
	err     error
}

type qualificationLab struct {
	url          string
	client       *http.Client
	core, bridge atomic.Int64
	handlers     sync.WaitGroup
}

func (lab *qualificationLab) expect(t testing.TB, core, bridge int64) {
	t.Helper()
	if lab.core.Load() != core || lab.bridge.Load() != bridge {
		t.Fatalf("unexpected upstream calls, Core %d/%d and Bridge %d/%d",
			lab.core.Load(), core, lab.bridge.Load(), bridge)
	}
}

// Include one unsafe display label per snapshot and a field outside the
// viewer contract on every row. Use identical input for both benchmarks.
func qualificationBodies() (core, bridge []byte) {
	const session = `{"title":"Example S01E02","source":"torrent","size_bytes":8589934592,"bytes_served":235929600,
		"reads":1800,"failed_reads":0,"stalls":2,"stalls_after_seek":1,"max_stall_ms":420,"confirmed":true,
		"session_age_seconds":218,"first_byte_ms":110,"ahead_bytes":1048576,"player_offset":235929600,
		"frontier_offset":236978176,"last_read_offset":235798528,"peers":2,"seeders":null,"rate_bps":100}`
	rows := func(row string, n int) string {
		row = strings.Replace(row, "{", `{"internal":"canary",`, 1)
		return "[" + strings.Replace(row, `"title":"`, `"title":"/canary/`, 1) + strings.Repeat(","+row, n-1) + "]"
	}
	core = []byte(strings.Replace(coreJSON, `"open_sessions":0`,
		`"open_sessions":64,"sessions_visible":true,"sessions":`+rows(session, 64), 1))
	bridge = []byte(`{"version":"2026.12.1","total_jobs":200,"truncated":false,"jobs":` + rows(jobJSON, 200) + "}")
	return core, bridge
}

func startQualification(t testing.TB, stream func(http.ResponseWriter, *http.Request, int64, []byte)) *qualificationLab {
	t.Helper()
	lab := &qualificationLab{client: &http.Client{Timeout: 12 * time.Second,
		Transport: &http.Transport{MaxIdleConnsPerHost: 4}}}
	upstream := func(name, token string, body []byte, calls *atomic.Int64) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if r.Method != "GET" || r.RequestURI != "/api/dashboard/v1" ||
				r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Cookie") != "" {
				t.Error("unexpected request reached synthetic source")
				http.Error(w, "denied", 403)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Set-Cookie", "canary")
			if name == "CORE" && stream != nil {
				stream(w, r, n, body)
				return
			}
			_, _ = w.Write(body)
		}))
		t.Cleanup(server.Close)
		path := filepath.Join(t.TempDir(), "synthetic")
		if err := os.WriteFile(path, []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DASHBOARD_"+name+"_TOKEN_FILE", path)
		t.Setenv("DASHBOARD_"+name+"_URL", server.URL)
	}
	core, bridge := qualificationBodies()
	upstream("CORE", "fl_"+strings.Repeat("a", 43), core, &lab.core)
	upstream("BRIDGE", strings.Repeat("b", 32), bridge, &lab.bridge)
	mux := routes()
	if err := registerSources(mux, sample); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lab.url = "http://" + listener.Addr().String()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	handler := newServer(sample, mux)
	if stream != nil {
		// Keep the Core timeout well beyond both the viewer client timeout
		// and the shared cancellation deadline. Benchmarks use production limits.
		coreHandler, _ := mux.Handler(httptest.NewRequest("GET", "/api/core", nil))
		coreHandler.(*source).client.Timeout = 30 * time.Second
		app := handler
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			lab.handlers.Add(1)
			defer lab.handlers.Done()
			app.ServeHTTP(w, r)
		})
	}
	go func() { done <- serve(ctx, listener, handler) }()
	t.Cleanup(func() {
		lab.client.CloseIdleConnections()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return lab
}

func (lab *qualificationLab) fetch(ctx context.Context, path string) qualificationResponse {
	req, err := http.NewRequestWithContext(ctx, "GET", lab.url+path, nil)
	if err != nil {
		return qualificationResponse{err: err}
	}
	req.SetBasicAuth("viewer", sample)
	req.Header.Set("Cookie", "synthetic=canary")
	res, err := lab.client.Do(req)
	if err != nil {
		return qualificationResponse{err: err}
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	return qualificationResponse{status: res.StatusCode, body: body, err: err,
		private: res.Header.Get("Cache-Control") == "no-store" && res.Header.Get("Set-Cookie") == ""}
}

// Build the expected viewer rows first, then encode torrent holds as the
// legacy stage and separate marker used by Bridge on the wire.
func qualificationBridgeJobs(b *testing.B, evidence bool) (input, want []byte) {
	b.Helper()
	var jobs []map[string]any
	for _, protocol := range []string{"torrent", "usenet"} {
		for i := range 100 {
			job := map[string]any{"app": "sonarr", "protocol": protocol, "title": fmt.Sprintf("Example S%02dE01E02E03", i+1),
				"stage": "staged", "outcome": "unknown", "reason": "none", "detail": ""}
			var counts map[string]int
			switch i % 5 {
			case 0:
				job["outcome"] = "partial"
				counts = map[string]int{"targets": 3, "imported": 1, "failed": 0, "ignored": 1}
			case 1:
				job["outcome"] = "mixed"
				counts = map[string]int{"targets": 3, "imported": 2, "failed": 1, "ignored": 0}
			case 2:
				job["app"], job["title"], job["outcome"] = "radarr", fmt.Sprintf("Example Film (%d)", 1920+i), "imported"
				counts = map[string]int{"targets": 1, "imported": 1, "failed": 0, "ignored": 0}
			case 3:
				job["stage"], job["reason"] = "on_hold", "temporary"
				if protocol == "torrent" {
					job["reason"] = "readiness"
				}
			case 4:
				job["stage"] = "in_progress"
				if protocol == "usenet" {
					job["stage"], job["reason"], job["detail"] = "failed", "rejected", "archive_header.checksum"
				}
			}
			if evidence {
				job["age_seconds"] = i * 60
				if counts != nil {
					job["import_evidence"] = counts
				}
			}
			jobs = append(jobs, job)
		}
	}
	encode := func() []byte {
		body, err := json.Marshal(map[string]any{"version": "2026.12.1", "total_jobs": 200, "truncated": false, "jobs": jobs})
		if err != nil {
			b.Fatal(err)
		}
		return body
	}
	want = encode()
	for _, job := range jobs {
		if job["reason"] == "readiness" {
			job["stage"], job["reason"], job["readiness_hold"] = "unknown", "unknown", true
		}
	}
	return encode(), want
}

func BenchmarkDashboardProjection(b *testing.B) {
	core, bridge := qualificationBodies()
	mixed, wantMixed := qualificationBridgeJobs(b, false)
	evidence, wantEvidence := qualificationBridgeJobs(b, true)
	secrets := []string{sample, base64.StdEncoding.EncodeToString([]byte("viewer:" + sample)),
		"fl_" + strings.Repeat("a", 43), strings.Repeat("b", 32)}
	for _, input := range []struct {
		name   string
		body   []byte
		bridge bool
		want   []byte
	}{
		{"Core64", core, false, nil},
		{"Bridge200", bridge, true, nil},
		{"BridgeMixed200", mixed, true, wantMixed},
		{"BridgeEvidence200", evidence, true, wantEvidence},
	} {
		b.Run(input.name, func(b *testing.B) {
			if input.want != nil {
				if got, ok := project(input.body, input.bridge, secrets); !ok || !bytes.Equal(got, input.want) {
					b.Fatal("unexpected projected jobs")
				}
			}
			b.ReportAllocs()
			b.SetBytes(int64(len(input.body)))
			var size int
			for b.Loop() {
				body, ok := project(input.body, input.bridge, secrets)
				if !ok {
					b.Fatal("projection failed")
				}
				size = len(body)
			}
			b.ReportMetric(float64(len(input.body)), "input-B")
			b.ReportMetric(float64(size), "output-B")
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "snapshots/s")
		})
	}
}

// Four closed-loop callers, two per source. ns/op measures amortized
// throughput, so report individual round-trip latency separately.
func BenchmarkDashboardHTTP(b *testing.B) {
	lab := startQualification(b, nil)
	latencies := make([]time.Duration, b.N)
	paths := [2]string{"/api/core", "/api/bridge"}
	ctx := b.Context()
	var workers sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	for worker := range 4 {
		workers.Go(func() {
			for i := worker; i < b.N; i += 4 {
				start := time.Now()
				res := lab.fetch(ctx, paths[i%2])
				latencies[i] = time.Since(start)
				if res.err != nil || res.status != 200 || len(res.body) == 0 || !res.private {
					b.Error("integrated request failed")
					return
				}
			}
		})
	}
	workers.Wait()
	b.StopTimer()
	lab.expect(b, int64((b.N+1)/2), int64(b.N/2))
	slices.Sort(latencies)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "requests/s")
	b.ReportMetric(float64(latencies[(b.N-1)/2])/1e6, "p50-ms")
	b.ReportMetric(float64(latencies[(95*b.N-1)/100])/1e6, "p95-ms")
}
