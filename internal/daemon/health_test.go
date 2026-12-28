package daemon

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func okCheck() checkResult   { return checkResult{OK: true, Reason: "ok"} }
func downCheck() checkResult { return checkResult{Reason: "unreachable"} }

func serveHealth(t *testing.T, h *healthChecks, method string) (*httptest.ResponseRecorder, healthReport) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.handler(rec, httptest.NewRequest(method, "/api/health", nil))
	var rep healthReport
	if method == http.MethodGet {
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("body is not JSON: %v: %s", err, rec.Body.String())
		}
	}
	return rec, rep
}

func TestHealthHandler(t *testing.T) {
	tests := []struct {
		name              string
		mount, eng, db    func() checkResult
		wantCode          int
		wantStatus        string
		wantFailing       string
		wantFailingReason string
	}{
		{"all ok", okCheck, okCheck, okCheck, 200, "ok", "", ""},
		{"engine down", okCheck, downCheck, okCheck, 503, "degraded", "engine", "unreachable"},
		{"db down", okCheck, okCheck, downCheck, 503, "degraded", "state_db", "unreachable"},
		{"mount down", downCheck, okCheck, okCheck, 503, "down", "mount", "unreachable"},
		{"mount and engine down", downCheck, downCheck, okCheck, 503, "down", "mount", "unreachable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := healthChecks{mount: tt.mount, engine: tt.eng, stateDB: tt.db, timeout: time.Second}
			rec, rep := serveHealth(t, &h, http.MethodGet)
			if rec.Code != tt.wantCode || rep.Status != tt.wantStatus {
				t.Fatalf("got %d %q, want %d %q", rec.Code, rep.Status, tt.wantCode, tt.wantStatus)
			}
			if len(rep.Checks) != 3 {
				t.Fatalf("want 3 checks, got %v", rep.Checks)
			}
			if tt.wantFailing != "" && rep.Checks[tt.wantFailing].Reason != tt.wantFailingReason {
				t.Fatalf("%s: %+v", tt.wantFailing, rep.Checks[tt.wantFailing])
			}
		})
	}
}

func TestHealthMountHangs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var starts, engines atomic.Int32
		h := healthChecks{
			mount: func() checkResult {
				if starts.Add(1) == 1 {
					<-release
					return downCheck()
				}
				return okCheck()
			},
			engine: func() checkResult {
				engines.Add(1)
				return okCheck()
			},
			stateDB:  okCheck,
			timeout:  healthCheckTimeout,
			warnings: func() []string { return []string{"no_play_webhook"} },
		}
		const requests = 100
		for i := range requests {
			start := time.Now()
			rec, rep := serveHealth(t, &h, http.MethodGet)
			if d := time.Since(start); d != healthCheckTimeout {
				t.Errorf("request %d took %v, want %v", i, d, healthCheckTimeout)
				break
			}
			if rec.Code != http.StatusServiceUnavailable || rep.Status != "down" ||
				rep.Checks["mount"] != (checkResult{Reason: "timeout"}) ||
				rep.Checks["engine"] != okCheck() || rep.Checks["state_db"] != okCheck() ||
				len(rep.Warnings) != 1 || rep.Warnings[0] != "no_play_webhook" ||
				rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
				t.Errorf("request %d got %d %v %+v", i, rec.Code, rec.Header(), rep)
				break
			}
		}
		close(release)
		synctest.Wait()
		if starts.Load() != 1 || engines.Load() != requests {
			t.Fatalf("got %d mount and %d engine checks, want 1 and %d", starts.Load(), engines.Load(), requests)
		}
		rec, rep := serveHealth(t, &h, http.MethodGet)
		if rec.Code != http.StatusOK || rep.Status != "ok" || rep.Checks["mount"] != okCheck() || starts.Load() != 2 {
			t.Fatalf("fresh check after release got %d %+v, starts %d", rec.Code, rep, starts.Load())
		}
	})
}

func TestHealthConcurrentReportsShareOnlyTheirComponent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var mount, engine, db atomic.Int32
		block := func(starts *atomic.Int32, result checkResult) func() checkResult {
			return func() checkResult {
				starts.Add(1)
				<-release
				return result
			}
		}
		disabled := checkResult{OK: true, Reason: "disabled"}
		h := healthChecks{
			mount: block(&mount, okCheck()), engine: block(&engine, downCheck()),
			stateDB: block(&db, disabled), timeout: healthCheckTimeout,
		}
		const requests = 100
		reports := make(chan healthReport, requests)
		for range requests {
			go func() { reports <- h.report() }()
		}
		synctest.Wait()
		// All three callbacks must have started without serializing on I/O.
		if mount.Load() != 1 || engine.Load() != 1 || db.Load() != 1 || len(reports) != 0 {
			t.Errorf("starts %d/%d/%d, early reports %d", mount.Load(), engine.Load(), db.Load(), len(reports))
		}
		other := healthChecks{mount: okCheck, engine: okCheck, stateDB: okCheck, timeout: healthCheckTimeout}
		if rep := other.report(); rep.Status != "ok" {
			t.Errorf("independent checker got %+v", rep)
		}
		close(release)
		for range requests {
			rep := <-reports
			if rep.Status != "degraded" || rep.Checks["mount"] != okCheck() ||
				rep.Checks["engine"] != downCheck() || rep.Checks["state_db"] != disabled {
				t.Fatalf("shared result got %+v", rep)
			}
		}
	})
}

func TestHealthWaitersHaveIndependentDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var starts atomic.Int32
		h := healthChecks{
			mount: okCheck, stateDB: okCheck, timeout: healthCheckTimeout,
			engine: func() checkResult {
				starts.Add(1)
				<-release
				return okCheck()
			},
		}
		first, second := make(chan healthReport, 1), make(chan healthReport, 1)
		start := time.Now()
		go func() { first <- h.report() }()
		time.Sleep(h.timeout / 2)
		go func() { second <- h.report() }()
		rep := <-first
		if time.Since(start) != h.timeout || rep.Status != "degraded" ||
			rep.Checks["engine"] != (checkResult{Reason: "timeout"}) {
			t.Errorf("first waiter after %v got %+v", time.Since(start), rep)
		}
		time.Sleep(h.timeout / 4)
		close(release)
		if rep := <-second; rep.Status != "ok" || starts.Load() != 1 {
			t.Fatalf("second waiter got %+v, starts %d", rep, starts.Load())
		}
	})
}

func TestHealthReasonsCarryNoPaths(t *testing.T) {
	virtualMountPath = "/definitely/not/a/mount"
	for name, res := range map[string]checkResult{"mount": checkMount()} {
		if res.OK || strings.ContainsAny(res.Reason, "/\\") {
			t.Fatalf("%s: %+v", name, res)
		}
	}
	_, rep := serveHealth(t, &healthChecks{mount: checkMount, engine: downCheck, stateDB: okCheck, timeout: time.Second}, http.MethodGet)
	for name, c := range rep.Checks {
		if strings.Contains(c.Reason, "/") {
			t.Fatalf("%s reason has a path: %q", name, c.Reason)
		}
	}
}

func TestHealthMethodNotAllowed(t *testing.T) {
	h := healthChecks{mount: okCheck, engine: okCheck, stateDB: okCheck, timeout: time.Second}
	rec, _ := serveHealth(t, &h, http.MethodPost)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("got %d %v", rec.Code, rec.Header())
	}
}

func TestRunHealthcheck(t *testing.T) {
	for _, tt := range []struct {
		code, want int
	}{{200, 0}, {503, 1}, {500, 1}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.code)
			_, _ = w.Write([]byte(`{"status":"x"}`))
		}))
		if got := runHealthcheck(srv.URL); got != tt.want {
			t.Errorf("HTTP %d: exit %d, want %d", tt.code, got, tt.want)
		}
		srv.Close()
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if got := runHealthcheck(url); got != 1 {
		t.Errorf("closed port: exit %d, want 1", got)
	}
}

func TestHealthStatus(t *testing.T) {
	ok, bad := okCheck(), downCheck()
	for _, c := range []struct {
		m, e, d checkResult
		want    string
	}{{ok, ok, ok, "ok"}, {ok, bad, ok, "degraded"}, {ok, ok, bad, "degraded"}, {bad, ok, ok, "down"}, {bad, bad, bad, "down"}} {
		if got := healthStatus(c.m, c.e, c.d); got != c.want {
			t.Errorf("%+v: got %q want %q", c, got, c.want)
		}
	}
}
