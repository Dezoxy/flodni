package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"
)

type testHealthRow struct {
	Samples int              `json:"samples"`
	P95     *int             `json:"p95_ms"`
	Last    *int64           `json:"last_success_unix"`
	History []map[string]int `json:"history"`
}

func healthRequest(h http.Handler, headers ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", "/api/version", nil)
	req.SetBasicAuth("viewer", sample)
	for _, value := range headers {
		req.Header.Add("X-Flodni-Health", value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func healthRows(t *testing.T, h http.Handler) map[string]testHealthRow {
	t.Helper()
	rec := healthRequest(h, "1")
	var data struct {
		Version string                   `json:"version"`
		Routes  map[string]testHealthRow `json:"routes"`
	}
	dec := json.NewDecoder(rec.Body)
	dec.DisallowUnknownFields()
	if rec.Code != 200 || rec.Header().Get("Cache-Control") != "no-store" || dec.Decode(&data) != nil ||
		data.Version != strings.TrimSpace(buildVersion) || data.Routes == nil {
		t.Fatal("missing or unsafe diagnostics")
	}
	return data.Routes
}

func TestHealthViewerBoundary(t *testing.T) {
	resetSources(t)
	h := configured(t)
	for _, values := range [][]string{nil, {"private"}, {"1", "1"}, {"1, 1"}} {
		if healthRequest(h, values...).Body.String() != "{\"version\":\""+strings.TrimSpace(buildVersion)+"\"}\n" {
			t.Fatal("version contract changed")
		}
	}
	for _, tc := range []struct {
		path  string
		login bool
		site  string
		code  int
	}{
		{"/api/version", false, "same-origin", 401}, {"/api/version", true, "cross-site", 403},
		{"/api/version?private", true, "same-origin", 404}, {"/healthz", false, "same-origin", 200},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		if tc.login {
			r.SetBasicAuth("viewer", sample)
		}
		r.Header.Set("X-Flodni-Health", "1")
		r.Header.Set("Sec-Fetch-Site", tc.site)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.code || strings.Contains(rec.Body.String(), "routes") {
			t.Fatal("diagnostics bypassed viewer gate")
		}
	}
	if len(healthRows(t, h)) != 0 {
		t.Fatal("unconfigured sources reported")
	}
}

func TestHealthRoutes(t *testing.T) {
	resetSources(t)
	var calls atomic.Int32
	photo := jpegSample(t, 10, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("X-Flodni-Health") != "" {
			t.Error("viewer header forwarded")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.RequestURI() {
		case "/api/dashboard/v1":
			_, _ = fmt.Fprint(w, coreJSON)
		case "/api/library/list?type=movies":
			_, _ = fmt.Fprint(w, "[]")
		case "/api/library/list?type=tv":
			_, _ = fmt.Fprint(w, "[private")
		case "/api/dashboard/artwork":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(photo)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	configure(t, "CORE", server.URL, "fl_"+strings.Repeat("x", 43))
	h := configured(t)
	rows := healthRows(t, h)
	if len(rows) != 4 || rows["core"].P95 != nil || rows["core"].Last != nil || rows["core"].History == nil {
		t.Fatal("bad empty routes")
	}
	h.ServeHTTP(httptest.NewRecorder(), artRequest(t.Context(), "private"))
	viewer(t.Context(), h, "/api/admin/access")
	viewer(t.Context(), h, "/api/core?private")
	for _, path := range []string{"core", "movies", "tv"} {
		viewer(t.Context(), h, "/api/"+path)
	}
	h.ServeHTTP(httptest.NewRecorder(), artRequest(t.Context(), sampleArtworkKey))
	rows = healthRows(t, h)
	if len(rows) != 4 || calls.Load() != 4 {
		t.Fatal("diagnostics added traffic or changed cardinality")
	}
	for _, name := range []string{"core", "movies", "tv", "artwork"} {
		row := rows[name]
		if row.Samples != 1 || row.P95 == nil || *row.P95 < 0 || len(row.History) != 1 || row.History[0]["samples"] != 1 || (row.Last == nil) != (name == "tv") {
			t.Fatalf("bad route sample for %s", name)
		}
	}
	if rows["tv"].History[0]["invalid"] != 1 {
		t.Fatal("bad list not classified")
	}
}

func TestHealthFailureClasses(t *testing.T) {
	resetSources(t)
	var mode atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch mode.Load() {
		case 0:
			_, _ = fmt.Fprint(w, bridgeJSON)
		case 1:
			w.WriteHeader(503)
			_, _ = fmt.Fprint(w, "private")
		case 2:
			_, _ = fmt.Fprint(w, "private")
		case 3:
			w.(http.Flusher).Flush()
			_, _ = fmt.Fprint(w, strings.Repeat(" ", maxSourceBody+1))
		case 4:
			<-r.Context().Done()
		case 5:
			panic(http.ErrAbortHandler)
		}
	}))
	defer server.Close()
	configure(t, "BRIDGE", server.URL, strings.Repeat("b", 32))
	mux := routes()
	if err := registerSources(mux, sample); err != nil {
		t.Fatal(err)
	}
	handler, _ := mux.Handler(httptest.NewRequest("GET", "/api/bridge", nil))
	s := handler.(*source)
	h := newServer(sample, mux)
	if viewer(t.Context(), h, "/api/bridge").Code != 200 {
		t.Fatal("valid response failed")
	}
	last := healthRows(t, h)["bridge"].Last
	for i := 1; i <= 5; i++ {
		mode.Store(int32(i))
		if i == 4 {
			s.client.Timeout = 50 * time.Millisecond
		} else {
			s.client.Timeout = 5 * time.Second
		}
		if viewer(t.Context(), h, "/api/bridge").Code != 502 {
			t.Fatal("wrong failure status")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	viewer(ctx, h, "/api/bridge")
	for range cap(s.slots) {
		s.slots <- struct{}{}
	}
	viewer(t.Context(), h, "/api/bridge")
	rows := healthRows(t, h)
	row := rows["bridge"]
	if len(rows) != 1 || row.Samples != 8 || last == nil || row.Last == nil || *row.Last != *last || len(row.History) != 1 {
		t.Fatal("unexpected success or counts")
	}
	for _, key := range []string{"upstream", "invalid", "too_large", "timeout", "transport", "canceled", "busy"} {
		if row.History[0][key] != 1 {
			t.Errorf("missing failure class %s", key)
		}
	}
}

func TestHealthWindowAndConcurrentSnapshots(t *testing.T) {
	var stats routeHealth
	stats.record(time.Unix(1000, 0), 0, routeOK)
	for n := 1; n <= 64; n++ {
		status := routeBusy
		if n == 1 {
			status = routeTimeout
		}
		stats.record(time.Unix(1000+int64(n), 0), time.Duration(n)*time.Millisecond, status)
	}
	row := stats.snapshot()
	if row.Samples != 64 || len(row.History) != 8 || *row.Last != 1000 || *row.P95 != 61 ||
		row.History[0]["timeout"] != 1 || row.History[0]["busy"] != 7 || row.History[7]["busy"] != 8 {
		t.Fatal("wrong window, chronology, p95 or last success")
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 100 {
				stats.record(time.Now(), time.Second, routeOK)
				if stats.snapshot().Samples != 64 {
					t.Error("unbounded sample count")
				}
			}
		})
	}
	wg.Wait()
}

func TestHealthPayloadLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		want routeResult
	}{
		{"dimensions", jpegSample(t, 961, 1), routeLarge},
		{"truncated", []byte("private"), routeInvalid},
		{"bytes", make([]byte, maxArtworkBytes+1), routeLarge},
	} {
		res := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"image/jpeg"}}, ContentLength: -1, Body: io.NopCloser(bytes.NewReader(tc.body))}
		if _, got := artworkBytes(res); got != tc.want {
			t.Errorf("artwork %s: got %q want %q", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name   string
		reader io.Reader
		want   routeResult
	}{
		{"oversized row", strings.NewReader("[\"" + strings.Repeat("x", maxLibraryRow) + "\"]"), routeLarge},
		{"truncated list", strings.NewReader("["), routeInvalid},
		{"transport", iotest.ErrReader(errors.New("private")), routeTransport},
		{"cancellation", iotest.ErrReader(context.Canceled), routeCanceled},
		{"body timeout", iotest.ErrReader(context.DeadlineExceeded), routeTimeout},
	} {
		if _, got := loadLibrary(t.Context(), tc.reader, "tv", nil); got != tc.want {
			t.Errorf("library %s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestHealthLibraryShortResponse(t *testing.T) {
	resetSources(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("type") == "movies" {
			// Valid JSON, but the upstream closes before sending the advertised body.
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "[]")
			return
		}
		// The HTTP body is complete. Only the JSON decoder sees an unexpected EOF.
		_, _ = io.WriteString(w, `[{"size":`)
	}))
	defer server.Close()
	configure(t, "CORE", server.URL, "fl_"+strings.Repeat("x", 43))
	h := configured(t)
	for name, want := range map[string]string{"movies": "transport", "tv": "invalid"} {
		if got := viewer(t.Context(), h, "/api/"+name); got.Code != 502 || got.Body.String() != "Source unavailable\n" {
			t.Fatal("unexpected failed list response")
		}
		row := healthRows(t, h)[name]
		if row.Last != nil || row.Samples != 1 || len(row.History) != 1 || row.History[0][want] != 1 {
			t.Errorf("%s history = %v, want one %s failure", name, row.History, want)
		}
	}
}
