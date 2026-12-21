package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	testDashboard = `{"open_sessions":4,"sessions_visible":false,"sessions":[],"version":"synthetic"}`
	testMetrics   = "# TYPE flodni_sessions_open gauge\nflodni_sessions_open 4\n"
)

type pollTransport func(*http.Request) (*http.Response, error)

func (f pollTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func pollResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}
}

func TestPollConfig(t *testing.T) {
	for _, tc := range []struct{ flag, mode, viewers, layout, mbps string }{
		{"", "matrix", "4", "separate", "25"},
		{"0", "matrix", "4", "separate", "25"},
		{"+1", "matrix", "4", "separate", "25"},
		{"1", "baseline", "4", "separate", "25"},
		{"1", "matrix", "8", "separate", "25"},
		{"1", "matrix", "4", "shared", "25"},
		{"1", "matrix", "4", "separate", "80"},
	} {
		setMatrix(t, tc.viewers, tc.layout, tc.mbps)
		t.Setenv("CAPACITY_POLL", tc.flag)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := readCapacity(ctx, tc.mode, "", ""); err == nil || err.Error() != "invalid CAPACITY_POLL" {
			t.Errorf("config %+v returned %v", tc, err)
		}
	}
}

func TestPollReader(t *testing.T) {
	setMatrix(t, "4", "separate", "25")
	t.Setenv("CAPACITY_POLL", "1")
	dir := t.TempDir()
	for id := range 4 {
		matrixFixture(t, dir, id, 12<<20)
	}
	if err := writeAtomic(filepath.Join(dir, "source.ready"), "1"); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		client := newPollClient()
		if client.Transport.(*http.Transport).Proxy != nil || client.Timeout <= 0 || client.Jar != nil {
			t.Fatal("poll client permits a proxy, unbounded waits or cookies")
		}
		calls := 0
		client.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
			path, body := "/api/dashboard/v1", testDashboard
			if calls%2 == 1 {
				path, body = "/metrics/prometheus", testMetrics
			}
			if r.Method != "GET" || r.URL.String() != "http://127.0.0.1:9080"+path || len(r.Header) != 0 {
				t.Fatal("unexpected request target, method or headers")
			}
			calls++
			time.Sleep(10 * time.Millisecond)
			return pollResponse(200, body), nil
		})
		start := time.Now()
		report, err := readCapacityWithPoll(t.Context(), "matrix", dir, dir, client)
		if err != nil || calls != 4 || report.Poll == nil {
			t.Fatalf("poll returned %v after %d calls", err, calls)
		}
		if elapsed := time.Since(start); elapsed != 95*(capacityChunk*8*time.Second/25000000) {
			t.Fatalf("poll changed viewer pacing to %v", elapsed)
		}
		data, err := json.Marshal(report.Poll)
		var got map[string]int
		if err != nil || json.Unmarshal(data, &got) != nil || len(got) != 6 || got["pairs"] != 2 || got["open_sessions"] != 4 ||
			got["gap_ms"] != 2000 || got["min_reads"] != 48 || got["dashboard_bytes"] != 2*len(testDashboard) || got["prometheus_bytes"] != 2*len(testMetrics) {
			t.Fatal("unexpected poll report")
		}
	})
}

func TestPollRejectsPartialEvidence(t *testing.T) {
	for _, tc := range []struct {
		name         string
		call, status int
		body, want   string
	}{
		{"redirect", 1, 302, "", "dashboard poll failed"},
		{"oversize dashboard", 1, 200, testDashboard + strings.Repeat(" ", 256<<10), "dashboard poll failed"},
		{"oversize metrics", 2, 200, testMetrics + strings.Repeat(" ", 2<<20), "prometheus poll failed"},
		{"missing aggregate", 3, 200, "{}", "dashboard poll failed"},
		{"wrong count", 3, 200, strings.Replace(testDashboard, "4", "3", 1), "dashboard poll failed"},
		{"duplicate count", 3, 200, `{"open_sessions":3,` + testDashboard[1:], "dashboard poll failed"},
		{"visible", 3, 200, strings.Replace(testDashboard, "false", "true", 1), "dashboard poll failed"},
		{"rows", 3, 200, strings.Replace(testDashboard, "[]", "[{}]", 1), "dashboard poll failed"},
		{"bad status", 4, 500, testMetrics, "prometheus poll failed"},
		{"duplicate gauge", 4, 200, testMetrics + testMetrics, "prometheus poll failed"},
		{"wrong gauge", 4, 200, "flodni_sessions_open 40\n", "prometheus poll failed"},
		{"transport", 4, 0, "", "prometheus poll failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := newPollClient()
				calls := 0
				client.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == tc.call {
						if tc.status == 0 {
							return nil, errors.New("synthetic transport detail")
						}
						res := pollResponse(tc.status, tc.body)
						res.Header = http.Header{"Location": []string{"/elsewhere"}}
						return res, nil
					}
					if calls%2 == 1 {
						return pollResponse(200, testDashboard), nil
					}
					return pollResponse(200, testMetrics), nil
				})
				if _, err := pollCore(t.Context(), client); err == nil || err.Error() != tc.want || calls != tc.call {
					t.Fatalf("poll returned %v after %d calls", err, calls)
				}
			})
		})
	}
}

func TestPollCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		client := newPollClient()
		calls := 0
		client.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return pollResponse(200, testDashboard), nil
			}
			return pollResponse(200, testMetrics), nil
		})
		start := time.Now()
		if _, err := pollCore(ctx, client); !errors.Is(err, context.DeadlineExceeded) || calls != 2 || time.Since(start) != time.Second {
			t.Fatalf("cancellation returned %v after %d calls", err, calls)
		}
	})
}

func TestPollOverlap(t *testing.T) {
	start := time.Now()
	span := func(a, b int) capacitySpan {
		return capacitySpan{start.Add(time.Duration(a) * time.Millisecond), start.Add(time.Duration(b) * time.Millisecond)}
	}
	p := pollEvidence{spans: [2]capacitySpan{span(10, 20), span(2020, 2030)}}
	readers := make([]capacityReader, 4)
	for id := range readers {
		readers[id].reads = []capacitySpan{span(0, 5), span(20, 25), span(30, 40), span(50, 60), span(2010, 2020), span(2040, 2050)}
	}
	if report, err := p.report(readers); err != nil || report.MinReads != 2 {
		t.Fatal("boundary reads counted or valid overlap rejected")
	}
	for i, bad := range map[int]capacitySpan{0: span(0, 11), 2: span(19, 40), 5: span(2025, 2029)} {
		before := readers[3].reads[i]
		readers[3].reads[i] = bad
		if _, err := p.report(readers); err == nil || err.Error() != "insufficient poll overlap" {
			t.Errorf("accepted insufficient overlap at read %d", i)
		}
		readers[3].reads[i] = before
	}
}
