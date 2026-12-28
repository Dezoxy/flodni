package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestImportPages(t *testing.T) {
	resetSources(t)
	const path = "/api/bridge/imports"
	key := strings.Repeat("ab", 16)
	token := strings.Repeat("r", 32)
	var calls atomic.Int32
	last := `{"schema":1,"version":"2026.12.1","batch":"` + key + `","total_jobs":201,"page":1,"jobs":[` + jobJSON + `]}`
	var response atomic.Value
	response.Store(last)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.RequestURI() != "/api/dashboard/v1/imports" ||
			r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Cookie") != "" ||
			r.Header.Get("X-Flodni-Page") != "1" || r.Header.Get("X-Flodni-Batch") != key || r.Header.Get("X-Private") != "" {
			t.Error("wrong request")
		}
		w.Header().Set("Content-Type", "application/json")
		if response.Load().(string) == "expired" {
			http.Error(w, "private", 409)
			return
		}
		_, _ = fmt.Fprint(w, response.Load())
	}))
	defer upstream.Close()
	configure(t, "BRIDGE", upstream.URL, token)
	app := configured(t)
	request := func(p string, headers ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		r.SetBasicAuth("viewer", sample)
		r.Header.Set("Cookie", "private")
		r.Header.Set("X-Private", "private")
		for i := 0; i < len(headers); i += 2 {
			r.Header.Add(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		return rec
	}
	const page = "X-Flodni-Page"
	const batch = "X-Flodni-Batch"
	for _, args := range [][]string{
		{}, {page, "1"}, {page, "-1"}, {page, "00"}, {page, "1000", batch, key},
		{page, "0", page, "0"}, {page, "0", batch, key}, {page, "1", batch, "bad"},
		{page, "1", batch, key, batch, key},
	} {
		if got := request(path, args...); got.Code != 400 {
			t.Fatalf("invalid page returned %d", got.Code)
		}
	}
	if request(path+"?q=private", page, "0").Code != 404 ||
		request(path, page, "0", "Sec-Fetch-Site", "cross-site").Code != 403 || calls.Load() != 0 {
		t.Fatal("unvalidated input reached Bridge")
	}
	get := func() *httptest.ResponseRecorder { return request(path, page, "1", batch, key) }
	response.Store(strings.Replace(last, "Épisode S01E02E03E04 1080p", token, 1))
	got := get()
	if got.Code != 200 || !strings.Contains(got.Body.String(), "Hidden title") ||
		strings.Contains(got.Body.String(), token) || got.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("missing or unsafe import projection")
	}
	for _, tc := range []struct{ extra, want string }{
		{`"timing_ms":{"admission":0}`, `"timing_ms":{"admission":0}`},
		{`"timing_ms":{"admission":0,"path":"private"}`, ""},
	} {
		response.Store(strings.Replace(last, jobJSON, withFields(jobJSON, tc.extra), 1))
		got := get()
		if got.Code != 200 || strings.Contains(got.Body.String(), "private") ||
			strings.Contains(got.Body.String(), "timing_ms") != (tc.want != "") || !strings.Contains(got.Body.String(), tc.want) {
			t.Error("unsafe or missing import page timing")
		}
	}
	for _, bad := range []string{
		bridgeJSON,
		strings.Replace(last, key, strings.Repeat("d", 32), 1),
		strings.Replace(last, "201,", "202,", 1),
		strings.Replace(last, `"page":1`, `"page":0`, 1),
		strings.Replace(last, `"schema":1`, `"schema":2`, 1),
		strings.Replace(last, `"page":1`, `"page":1,"page":1`, 1),
		strings.Replace(last, jobJSON, "", 1),
		last + strings.Repeat(" ", maxSourceBody),
	} {
		response.Store(bad)
		if got := get(); got.Code != 502 || strings.Contains(got.Body.String(), key) {
			t.Fatal("unsafe or malformed batch accepted")
		}
	}
	response.Store("expired")
	if got := get(); got.Code != 409 || strings.Contains(got.Body.String(), "private") {
		t.Fatal("lost expiry or exposed upstream error")
	}
	routes := healthRows(t, app)
	history := routes["bridge"]
	if len(routes) != 1 || history.Samples != int(calls.Load()) || history.P95 == nil ||
		len(history.History) == 0 || history.History[len(history.History)-1]["upstream"] != 1 {
		t.Fatal("Bridge history must time each page and count an expiry as upstream")
	}
}

func TestImportFirstPage(t *testing.T) {
	key := strings.Repeat("ab", 16)
	first := `{"schema":1,"version":"2026.12.1","batch":"` + key + `","total_jobs":0,"page":0,"jobs":[],"private":true,"status":{"sampled_at":1,"history_checks":false,"usenet":"enabled","groups":[]}}`
	headers := http.Header{"X-Flodni-Page": {"0"}}
	data, ok := projectImportPage([]byte(first), headers, nil)
	if !ok || strings.Contains(string(data), "private") || !strings.Contains(string(data), "status") {
		t.Fatal("missing or unsafe first page")
	}
	for _, bad := range []string{
		first + "{}",
		strings.Replace(first, "status", "summary", 1),
		strings.Replace(first, key, "bad", 1),
		strings.Replace(first, "2026.12.1", "bad", 1),
		strings.Replace(first, "jobs\":0", "jobs\":200001", 1),
	} {
		if _, ok := projectImportPage([]byte(bad), headers, nil); ok {
			t.Fatal("malformed first page accepted")
		}
	}
	if _, ok := projectImportPage([]byte(first), headers, []string{key}); ok {
		t.Fatal("batch exposed a credential")
	}
}

func TestImportPageTotalBounds(t *testing.T) {
	key := strings.Repeat("ab", 16)
	headers := http.Header{"X-Flodni-Page": {"1"}, "X-Flodni-Batch": {key}}
	rows := strings.Repeat(jobJSON+",", 199) + jobJSON
	for _, total := range []int64{-1 << 63, -1, 0, 200, 400, 200_000, 200_001} {
		raw := fmt.Sprintf(`{"schema":1,"version":"2026.12.1","batch":"%s","total_jobs":%d,"page":1,"jobs":[%s]}`, key, total, rows)
		_, ok := projectImportPage([]byte(raw), headers, nil)
		if ok != (total == 400 || total == 200_000) {
			t.Errorf("unexpected projection for total %d", total)
		}
	}
}

func TestImportAttempt(t *testing.T) {
	tag := strings.Repeat("cd", 16)
	key := strings.Repeat("ab", 16)
	header := http.Header{"X-Flodni-Page": {"1"}, "X-Flodni-Batch": {key}}
	for _, tc := range []struct {
		field, title, secret string
		want                 bool
	}{
		{`"attempt":"` + tag + `"`, "Fixture", "", true},
		{`"attempt":"` + tag + `"`, "Hidden title", "", false},
		{`"attempt":"` + tag + `"`, "/hidden", "", false},
		{`"attempt":"` + tag + `"`, "Fixture", tag[1:12], false},
		{`"attempt":42`, "Fixture", "", false},
		{`"attempt":["` + tag + `"]`, "Fixture", "", false},
		{`"attempt":"` + tag + `f"`, "Fixture", "", false},
		{`"attempt":"` + strings.ToUpper(tag) + `"`, "Fixture", "", false},
		{`"attempt":"` + tag + `","Attempt":"` + tag + `"`, "Fixture", "", false},
	} {
		row := strings.Replace(withFields(jobJSON, tc.field), "Épisode S01E02E03E04 1080p", tc.title, 1)
		var secrets []string
		if tc.secret != "" {
			secrets = []string{tc.secret}
		}
		full := []byte(`{"schema":1,"version":"2026.12.1","batch":"` + key + `","total_jobs":201,"page":1,"jobs":[` + row + `]}`)
		page, ok := projectImportPage(full, header, secrets)
		summary, valid := project([]byte(strings.Replace(bridgeJSON, jobJSON, row, 1)), true, secrets)
		for _, data := range [][]byte{page, summary} {
			if !ok || !valid || strings.Contains(string(data), `"attempt":`) != tc.want ||
				strings.Contains(string(data), tag) != tc.want {
				t.Errorf("unexpected attempt projection for %q", tc.field)
			}
		}
	}
}
