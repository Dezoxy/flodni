package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestSharedSeekConfig(t *testing.T) {
	for _, tc := range []struct{ flag, mode, count, layout, rate string }{
		{"", "matrix", "2", "shared", "25"},
		{"other", "matrix", "2", "shared", "25"},
		{"scan", "outage", "2", "shared", "25"},
		{"baseline", "matrix", "2", "separate", "25"},
		{"scan", "matrix", "4", "shared", "25"},
		{"scan", "matrix", "2", "shared", "8"},
	} {
		setMatrix(t, tc.count, tc.layout, tc.rate)
		t.Setenv("CAPACITY_SHARED_SEEK", tc.flag)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := readCapacity(ctx, tc.mode, "", ""); err == nil || err.Error() != "invalid CAPACITY_SHARED_SEEK" {
			t.Fatalf("accepted %+v: %v", tc, err)
		}
	}
}

func sharedBody(name string, off, end int64, ahead string) string {
	return fmt.Sprintf(`{"open":[{"id":7,"outcome":"open","path":"/mnt/flodni-real/%s","size":%d,"last_read_offset":%d,"last_read_end":%d,"ahead_bytes":%s}]}`, name, capacitySize, off, end, ahead)
}

func sharedResponse(name string, call int) *http.Response {
	off := []int64{160 << 20, 48 << 20, 0, 48 << 20}[call%4]
	ahead := []string{"0", "null", "4096", "8192"}[call%4]
	return pollResponse(200, sharedBody(name, off, off+4096, ahead))
}

func TestSharedSeekRegions(t *testing.T) {
	for _, tc := range []struct {
		start, end int64
		want       string
	}{
		{160 << 20, 178 << 20, "A"}, {48 << 20, 66 << 20, "B"},
		{178<<20 - 1, 178 << 20, "A"}, {48 << 20, 48<<20 + 1, "B"},
		{80 << 20, 84 << 20, "scanner"}, {112 << 20, 116 << 20, "scanner"},
		{144 << 20, 148 << 20, "scanner"}, {192 << 20, 196 << 20, "scanner"},
		{0, 128 << 10, "other"}, {160<<20 - 1, 160<<20 + 1, "other"},
		{66<<20 - 1, 66<<20 + 1, "other"}, {48 << 20, 178 << 20, "other"},
		{80 << 20, 112 << 20, "other"}, {178 << 20, 178<<20 + 1, "other"},
	} {
		s := sharedSummary{Phase: "scan"}
		for _, ahead := range []string{"null", "0", "4096"} {
			if err := s.sample([]byte(sharedBody("file", tc.start, tc.end, ahead)), "file"); err != nil {
				t.Fatal(err)
			}
		}
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Regions map[string]struct{ Samples, Known, Empty int }
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		r := got.Regions[tc.want]
		if len(got.Regions) != 4 || r.Samples != 3 || r.Known != 2 || r.Empty != 1 || s.Known != 2 || s.Empty != 1 {
			t.Errorf("range %+v: %s", tc, raw)
		}
	}
}

func TestSharedSeekMissingRegion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newPollClient()
		calls := 0
		client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return sharedResponse("file", calls%2), nil // B always unknown.
		})
		sought := make(chan struct{}, 2)
		sought <- struct{}{}
		sought <- struct{}{}
		s := sharedSummary{Phase: "baseline"}
		_, err := s.observe(t.Context(), nil, client, "file", sought, nil)
		if err == nil || err.Error() != "shared coverage unavailable" || calls != 48 {
			t.Fatalf("missing B coverage: calls %d, err %v", calls, err)
		}
	})
}

func TestSharedSeekReader(t *testing.T) {
	setMatrix(t, "2", "shared", "25")
	dir := t.TempDir()
	path := matrixFixture(t, dir, 0, 196<<20)
	if err := writeAtomic(filepath.Join(dir, "source.ready"), "1"); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"baseline", "scan"} {
		t.Setenv("CAPACITY_SHARED_SEEK", phase)
		synctest.Test(t, func(t *testing.T) {
			client := newPollClient()
			calls := 0
			var previous time.Time
			client.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.String() != "http://127.0.0.1:9080/api/sessions?outcome=open" {
					t.Fatal("unexpected session target")
				}
				if calls > 0 && time.Since(previous) != 67*time.Millisecond {
					t.Errorf("poll spacing %s", time.Since(previous))
				}
				previous = time.Now()
				calls++
				return sharedResponse("fixture-0", calls), nil
			})
			report, err := readCapacityWithPoll(t.Context(), "matrix", dir, dir, client)
			if err != nil {
				t.Fatal(err)
			}
			shared := report.Shared
			if calls != 48 || shared == nil || shared.Phase != phase || shared.Known != 36 || shared.Empty != 12 || len(report.Viewers) != 2 {
				t.Fatalf("invalid session samples %+v, calls %d", shared, calls)
			}
			if (phase == "scan" && (shared.Opens != 4 || report.ScanBytes != 16<<20)) || (phase == "baseline" && (shared.Opens != 0 || report.ScanBytes != 0)) {
				t.Fatal("incorrect scan")
			}
			for id, v := range report.Viewers {
				if v.Bytes != 24<<20 || v.Shared == nil || v.Shared.SeekMiB != []int{160, 48}[id] || v.Shared.Overlap < 2 || v.Shared.ObservedSeconds < 8 ||
					(phase == "scan") != (v.Shared.DuringScan >= 2) {
					t.Fatalf("invalid viewer %+v, %+v", v, v.Shared)
				}
			}
		})
	}
	// Corrupt the last byte delivered to each viewer and the final scan.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	corrupt := func(offset int64) {
		b := make([]byte, 1)
		if _, err := f.ReadAt(b, offset); err != nil {
			t.Fatal(err)
		}
		b[0] ^= 1
		if _, err := f.WriteAt(b, offset); err != nil {
			t.Fatal(err)
		}
	}
	for i, offset := range []int64{(178 << 20) - 1, (66 << 20) - 1, (196 << 20) - 1} {
		corrupt(offset)
		synctest.Test(t, func(t *testing.T) {
			client := newPollClient()
			calls := 0
			client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
				calls++
				return sharedResponse("fixture-0", calls), nil
			})
			_, err := readCapacityWithPoll(t.Context(), "matrix", dir, dir, client)
			want := []string{"viewer A: read 192", "viewer B: read 192", "shared scan: read 32"}[i]
			if err == nil || err.Error() != want+": wrong bytes" {
				t.Fatalf("corruption at %d: %v", offset, err)
			}
		})
		corrupt(offset)
	}
}

func TestSharedSeekLateViewer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// When B finishes seeking, A has two reads left. Both viewers
		// make progress, but A finishes before the third poll.
		const interval = 42 * time.Millisecond
		readers := make([]capacityReader, 2)
		for id := range readers {
			r := &readers[id]
			r.interval = interval
			r.open = time.Now().Add(-(capacityReads-3)*interval - time.Millisecond)
			for i := range capacityReads {
				start := r.open.Add(time.Duration(i) * interval)
				end := start.Add(time.Millisecond)
				if id == 1 && i >= capacityPrefix {
					end = time.Now().Add(time.Duration(i-capacityPrefix) * interval)
					if i > capacityPrefix {
						start = end.Add(-time.Millisecond)
					}
				}
				r.reads = append(r.reads, capacitySpan{start, end})
			}
		}
		client := newPollClient()
		calls := 0
		client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
			calls++
			return sharedResponse("file", calls), nil
		})
		sought := make(chan struct{}, 2)
		sought <- struct{}{}
		sought <- struct{}{}
		summary := sharedSummary{Phase: "baseline"}
		window, err := summary.observe(t.Context(), nil, client, "file", sought, nil)
		if err != nil {
			t.Fatal(err)
		}
		if calls != 48 || window.polls[47].end.Sub(window.polls[0].start) != 47*67*time.Millisecond {
			t.Fatal("incomplete poll window")
		}
		if _, err := sharedEvidence(readers, window); err == nil || err.Error() != "shared polls outside viewer window" {
			t.Fatalf("baseline polls outlasted viewer A: %v", err)
		}
	})
}

func TestSharedSeekPollDuringScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origin := time.Now()
		at := func(ms int) time.Time { return origin.Add(time.Duration(ms) * time.Millisecond) }
		reader := capacityReader{open: at(-3000), interval: 42 * time.Millisecond}
		for i := range capacityReads {
			ms := (i-capacityPrefix)*42 - 900
			reader.reads = append(reader.reads, capacitySpan{at(ms), at(ms + 1)})
		}
		client := newPollClient()
		calls := 0
		client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 2 {
				time.Sleep(500 * time.Millisecond) // Poll 2 spans [67, 567] ms.
			} else {
				time.Sleep(5 * time.Millisecond)
			}
			return sharedResponse("file", calls), nil
		})
		sought := make(chan struct{}, 2)
		sought <- struct{}{}
		sought <- struct{}{}
		s := sharedSummary{Phase: "baseline"}
		window, err := s.observe(t.Context(), nil, client, "file", sought, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			begin, end int
			ok         bool
		}{
			{-500, -100, false}, // All polls after the scan.
			{3900, 4300, false}, // All polls before the scan.
			{30, 450, false},    // Response arrives after scan.
			{100, 569, false},   // One poll straddles each boundary.
			{100, 450, false},   // One poll straddles both boundaries.
			{67, 567, true},     // Precisely one complete poll.
		} {
			window.scan = capacitySpan{at(tc.begin), at(tc.end)}
			_, err := sharedEvidence([]capacityReader{reader, reader}, window)
			if (tc.ok && err != nil) || (!tc.ok && (err == nil || err.Error() != "no complete poll during shared scan")) {
				t.Errorf("scan [%d,%d] ms: %v", tc.begin, tc.end, err)
			}
		}
	})
}

func TestSharedSeekEvidence(t *testing.T) {
	start := time.Now()
	reader := capacityReader{open: start, interval: 42 * time.Millisecond, jump: 160 << 20}
	for i := range capacityReads {
		duration := time.Millisecond
		switch i {
		case 0:
			duration = 100 * time.Millisecond
		case 1:
			duration = 42 * time.Millisecond
		case 2:
			duration = 43 * time.Millisecond
		case capacityPrefix:
			duration = 501 * time.Millisecond
		case capacityPrefix + 1:
			duration = 500 * time.Millisecond
		}
		reader.reads = append(reader.reads, capacitySpan{start, start.Add(duration)})
		start = start.Add(time.Second)
	}
	readers := []capacityReader{reader, reader}
	window := capacitySpan{reader.reads[50].start, reader.reads[53].end}
	var polls sharedPolls
	for i := range polls {
		polls[i] = reader.reads[capacityPrefix+1+i]
	}
	got, err := sharedEvidence(readers, sharedWindow{polls: polls, scan: window})
	if err != nil || got[0].LongestMS != 501 || got[0].SlowReads != 2 || got[0].DeadlineMisses != 2 || got[0].DuringScan != 4 {
		t.Fatalf("shared evidence %+v: %v", got, err)
	}
	for _, bad := range []capacitySpan{
		{reader.reads[0].start, window.end},
		{window.start, reader.reads[50].end},
		{window.start, start},
	} {
		if _, err := sharedEvidence(readers, sharedWindow{polls: polls, scan: bad}); err == nil {
			t.Fatal("accepted scan outside shared window or without progress")
		}
	}
	for _, bad := range []capacitySpan{
		{reader.reads[capacityPrefix].end.Add(-time.Nanosecond), window.end},
		{window.start, reader.reads[capacityReads-1].end.Add(time.Nanosecond)},
		{window.end, window.start},
	} {
		invalid := polls
		invalid[3] = bad
		for _, scan := range []capacitySpan{{}, window} {
			if _, err := sharedEvidence(readers, sharedWindow{polls: invalid, scan: scan}); err == nil {
				t.Fatal("accepted invalid poll timing")
			}
		}
	}
	readers[1].reads = append([]capacitySpan(nil), reader.reads...)
	for i := range readers[1].reads {
		readers[1].reads[i].start = readers[1].reads[i].start.Add(150 * time.Second)
		readers[1].reads[i].end = readers[1].reads[i].end.Add(150 * time.Second)
	}
	if _, err := sharedEvidence(readers, sharedWindow{polls: polls}); err == nil {
		t.Fatal("accepted disjoint post-seek intervals")
	}
}

func TestSharedSeekSession(t *testing.T) {
	body := sharedBody("file", 123, 999, "0")
	for _, change := range [][2]string{
		{"file", "other"}, {"123", "-1"}, {"123", "999"}, {"123", "1000"},
		{"123", "null"}, {"123", "1.5"}, {`"last_read_offset":123,`, ""},
		{"123", `123,"last_read_offset":0`}, {"999", "0"}, {"999", fmt.Sprint(capacitySize)}, {"999", "null"},
		{"\":0}", "\":-1}"}, {"\":0}", "\":0,\"ahead_bytes\":12}"},
		{"\":0}", "\":" + fmt.Sprint(capacitySize) + "}"}, {"\":0}", "\":0},{}"},
	} {
		var s sharedSummary
		if err := s.sample([]byte(strings.Replace(body, change[0], change[1], 1)), "file"); err == nil {
			t.Errorf("accepted %+v", change)
		}
	}
}
