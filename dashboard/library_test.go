package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const libraryHash = "ab1234cd000000000000000000000000ef4321ba"
const libraryMovie = `{"path":"/private/Paper_Moons_2025_2160p_DV_5.1_REMUX_ef4321ba.mkv","hash":"` + libraryHash + `","size":345,"linked":null,"warm_policy":"normal","fuse_path":"/private","imdb":"tt1234567","file_index":10,"title":"private"}`
const libraryTV = `{"path":"/private/Téli_út_S01E02_ab1234cd.mkv","hash":"` + libraryHash + `","size":0,"linked":true,"season":1,"episode":2,"warm_policy":"cold"}`

func libraryServer(t *testing.T, handler http.HandlerFunc) http.Handler {
	t.Helper()
	resetSources(t)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	configure(t, "CORE", server.URL, "fl_"+strings.Repeat("x", 43))
	return configured(t)
}

func TestLibraryRoutes(t *testing.T) {
	resetSources(t)
	for _, route := range []string{"/api/movies", "/api/tv"} {
		if viewer(t.Context(), configured(t), route).Code != 404 {
			t.Fatal("library available without Core")
		}
	}
	var calls atomic.Int32
	app := libraryServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer fl_"+strings.Repeat("x", 43) {
			t.Error("wrong method or source credential")
		}
		for _, name := range []string{"Cookie", "X-Forwarded-For", "Origin", "Sec-Fetch-Site", "Accept-Encoding"} {
			if r.Header.Get(name) != "" {
				t.Errorf("unexpected upstream header %s", name)
			}
		}
		w.Header().Set("Set-Cookie", "private")
		w.Header().Set("Content-Type", "application/json")
		switch r.RequestURI {
		case "/api/library/list?type=movies":
			_, _ = fmt.Fprint(w, "["+libraryMovie+"]")
		case "/api/library/list?type=tv":
			_, _ = fmt.Fprint(w, "["+libraryTV+"]")
		default:
			t.Error("unexpected Core route")
		}
	})
	for _, path := range []string{"/api/movies", "/api/tv"} {
		unauthorized := httptest.NewRecorder()
		app.ServeHTTP(unauthorized, httptest.NewRequest("GET", path, nil))
		if unauthorized.Code != 401 || viewer(t.Context(), app, path+"?type=gaps").Code != 404 {
			t.Error("route requires signed-in viewer and literal path")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("unexpected background request")
	}
	for _, tc := range []struct{ path, want string }{
		{"/api/movies", `{"items":[{"title":"Paper Moons 2025","size_bytes":345,"season":0,"episode":0,"linked":null,"warm_policy":"normal"}],"truncated":false}`},
		{"/api/tv", `{"items":[{"title":"Téli út S01E02","size_bytes":0,"season":1,"episode":2,"linked":true,"warm_policy":"cold"}],"truncated":false}`},
	} {
		got := viewer(t.Context(), app, tc.path)
		if got.Code != 200 || got.Header().Get("Cache-Control") != "no-store" ||
			got.Header().Get("Content-Type") != "application/json" || got.Header().Get("Set-Cookie") != "" ||
			got.Body.String() != tc.want {
			t.Fatalf("unexpected projection %s, status %d", tc.path, got.Code)
		}
	}
	if calls.Load() != 2 {
		t.Error("each request should fetch once")
	}
}

func TestLibraryTitle(t *testing.T) {
	for _, tc := range []struct{ kind, name, want string }{
		{"movies", "North_Wind_1080p_ef4321ba.mkv", "North Wind"},
		{"movies", "North_Wind_2160p_HDR_Atmos_REMUX_EF4321BA.mkv", "North Wind"},
		{"tv", "Winter’s_Edge_S01E1234_AB1234CD.mkv", "Winter’s Edge S01E1234"},
		{"tv", strings.Repeat("é", 76) + "z_S01E02_ab1234cd.mkv", strings.Repeat("é", 76) + "z S01E02"},
		{"tv", strings.Repeat("é", 77) + "_S01E02_ab1234cd.mkv", "Hidden title"},
		{"tv", "Show_S01E02_ef4321ba.mkv", "Hidden title"},
		{"movies", "Show_S01E02_ab1234cd.mkv", "Hidden title"},
		{"movies", "Private_1080p_ab1234cd.mkv", "Hidden title"},
		{"movies", "ab1234cd_1080p_ef4321ba.mkv", "Hidden title"},
		{"tv", "Episode_S01E02_ab1234cd.mkv.bak", "Hidden title"},
		{"tv", "Show_S01E02_ab1234cd.mkv/", "Hidden title"},
		{"tv", "Episode_192_0_2_1_S01E02_ab1234cd.mkv", "Hidden title"},
		{"tv", "Episode_tt1234567_S01E02_ab1234cd.mkv", "Hidden title"},
		{"tv", "Token_Example_S01E02_ab1234cd.mkv", "Hidden title"},
		{"tv", "tracker.example_S01E02_ab1234cd.mkv", "Hidden title"},
		{"tv", "Private\\Path_S01E02_ab1234cd.mkv", "Hidden title"},
		{"tv", "North_Fixture_S01E02_ab1234cd.mkv", "Hidden title"},
	} {
		if got := libraryTitle(tc.kind, "/private/"+tc.name, libraryHash, []string{"North Fixture"}); got != tc.want {
			t.Errorf("unexpected title for synthetic %s file %q", tc.kind, tc.name)
		}
	}
	if libraryTitle("tv", "Show_S01E02_ab1234cd.mkv", "ab1234cd", nil) != "Hidden title" {
		t.Error("invalid hash allowed a title")
	}
}

func TestLibraryShape(t *testing.T) {
	for _, raw := range []string{"", "null", "{}", "[null]", "[] []", "[" + libraryMovie, "[] private",
		"[" + libraryMovie + ",]", "[" + libraryMovie + ",{}]"} {
		if _, ok := projectLibrary(t.Context(), strings.NewReader(raw), "movies", nil); ok {
			t.Error("accepted invalid library")
		}
	}
	for _, pair := range [][2]string{
		{`"size":345`, `"size":345,"size":12`}, {`"size":345`, `"Size":345`},
		{`"size":345`, `"size":9007199254740992`}, {`"size":345`, `"size":-1`},
		{`"path"`, `"Path"`}, {`"hash"`, `"other"`}, {"Paper", "\xff"},
		{`"linked":null`, `"linked":1`}, {`"linked":null`, `"episode":null,"linked":true`},
		{`"linked":null`, `"season":0.5,"linked":true`}, {`"linked":null,`, ""},
		{`"warm_policy":"normal"`, `"warm_policy":false`},
	} {
		raw := "[" + strings.Replace(libraryMovie, pair[0], pair[1], 1) + "]"
		if _, ok := projectLibrary(t.Context(), strings.NewReader(raw), "movies", nil); ok {
			t.Errorf("accepted malformed field %s", pair[0])
		}
	}
	raw := strings.ReplaceAll(strings.ReplaceAll(libraryMovie, "normal", "private"), "null", "false")
	got, ok := projectLibrary(t.Context(), strings.NewReader("["+raw+"]"), "movies", nil)
	if !ok || !bytes.Contains(got, []byte(`"warm_policy":"unknown"`)) ||
		!bytes.Contains(got, []byte(`"linked":false`)) || bytes.Contains(got, []byte("private")) {
		t.Error("unknown policy should not expose source text")
	}
}

func TestLibraryLimit(t *testing.T) {
	const row = `{"path":"","hash":"","size":0,"linked":false}`
	for _, n := range []int{0, 50000, 50001} {
		body := "[" + strings.TrimSuffix(strings.Repeat(row+",", n), ",") + "]"
		data, ok := projectLibrary(t.Context(), strings.NewReader(body), "movies", nil)
		var out struct {
			Items []struct {
				WarmPolicy string `json:"warm_policy"`
			}
			Truncated bool
		}
		if !ok || json.Unmarshal(data, &out) != nil || len(out.Items) != min(n, 50000) ||
			out.Truncated != (n > 50000) || (n > 0 && out.Items[0].WarmPolicy != "unknown") ||
			(n == 0 && !bytes.Contains(data, []byte(`"items":[]`))) {
			t.Fatalf("bad truncation at %d", n)
		}
	}
}

func TestLibraryBodyBound(t *testing.T) {
	var attempt atomic.Int32
	app := libraryServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		n := int(attempt.Add(1))
		if n == 3 {
			w.Header().Set("Content-Length", fmt.Sprint(maxLibraryBody+1))
			return
		}
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "[]")
		chunk := strings.Repeat(" ", 65536)
		for remaining := maxLibraryBody - 2 + (n - 1); remaining > 0; remaining -= len(chunk) {
			if _, err := io.WriteString(w, chunk[:min(remaining, len(chunk))]); err != nil {
				return
			}
		}
	})
	for _, want := range []int{200, 502, 502} {
		got := viewer(t.Context(), app, "/api/movies")
		if got.Code != want {
			t.Fatalf("body boundary status %d, want %d", got.Code, want)
		}
	}
}

func TestLibrarySingleFlight(t *testing.T) {
	entered := make(chan struct{}, 2)
	app := libraryServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.RequestURI == "/api/dashboard/v1" {
			_, _ = io.WriteString(w, coreJSON)
			return
		}
		entered <- struct{}{}
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- viewer(ctx, app, "/api/movies").Code }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first library request did not start")
	}
	if viewer(t.Context(), app, "/api/tv").Code != 502 || len(entered) != 0 {
		t.Fatal("second library request should fail without a Core call")
	}
	if viewer(t.Context(), app, "/api/core").Code != 200 {
		t.Fatal("library request blocked Core summary")
	}
	cancel()
	select {
	case code := <-done:
		if code != 502 {
			t.Fatalf("cancelled request returned %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled request blocked")
	}
}

func TestLibraryRowBudget(t *testing.T) {
	// Leave room for escaped paths while bounding the per-object field map.
	for _, n := range []int{64 << 10, (64 << 10) + 1} {
		raw := "[" + libraryMovie[:len(libraryMovie)-1] + strings.Repeat(" ", n-len(libraryMovie)) + "}]"
		_, ok := projectLibrary(t.Context(), strings.NewReader(raw), "movies", nil)
		if ok != (n == 64<<10) {
			t.Errorf("unexpected result for %d byte object", n)
		}
	}
}

func TestLibraryEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, row, evidence, windows, read, age string
	}{
		{"complete", libraryMovie, `"windows":"complete","readability":"warmed","read_age":"under_day"`, "complete", "warmed", "under_day"},
		{"failed", libraryMovie, `"windows":"partial","readability":"failed","read_age":"older"`, "partial", "failed", "older"},
		{"conflict", libraryMovie, `"windows":"size_mismatch","readability":"warmed","read_age":"under_day"`, "size_mismatch", "", ""},
		{"legacy", libraryMovie, `"readability":"present","read_age":"older"`, "", "present", ""},
		{"unknown", libraryMovie, `"windows":"private","readability":{"private":true},"read_age":"older"`, "", "", ""},
		{"bad age", libraryMovie, `"readability":"failed","read_age":"private"`, "", "failed", ""},
		{"no size", libraryTV, `"file_index":1,"windows":"complete","readability":"warmed"`, "", "", ""},
		{"no index", strings.Replace(libraryMovie, `"file_index":10`, `"file_index":0`, 1), `"windows":"complete","readability":"warmed"`, "", "", ""},
		{"bad hash", strings.Replace(libraryMovie, libraryHash, "invalid", 1), `"windows":"complete","readability":"warmed"`, "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "[" + strings.TrimSuffix(tc.row, "}") + "," + tc.evidence + "}]"
			data, ok := projectLibrary(t.Context(), strings.NewReader(raw), "movies", nil)
			var result struct{ Items []map[string]any }
			if !ok || json.Unmarshal(data, &result) != nil || len(result.Items) != 1 || bytes.Contains(data, []byte("private")) ||
				bytes.Contains(data, []byte("file_index")) || bytes.Contains(data, []byte(libraryHash)) {
				t.Fatalf("unsafe or unavailable response: %s", data)
			}
			for key, want := range map[string]string{"windows": tc.windows, "readability": tc.read, "read_age": tc.age} {
				got, exists := result.Items[0][key]
				if exists != (want != "") || exists && got != want {
					t.Errorf("%s = %v, want %q", key, got, want)
				}
			}
		})
	}
}
