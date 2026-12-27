package main

import (
	"context"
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
			client.Transport = pollTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.String() != "http://127.0.0.1:9080/api/sessions?outcome=open" {
					t.Fatal("unexpected session target")
				}
				calls++
				ahead := []string{"0", "null", "4096", "8192"}[calls-1]
				return pollResponse(200, fmt.Sprintf(`{"open":[{"id":7,"outcome":"open","path":"/mnt/flodni-real/fixture-0","size":%d,"last_read_end":999,"ahead_bytes":%s}]}`, capacitySize, ahead)), nil
			})
			report, err := readCapacityWithPoll(t.Context(), "matrix", dir, dir, client)
			if err != nil {
				t.Fatal(err)
			}
			shared := report.Shared
			if calls != 4 || shared == nil || shared.Phase != phase || shared.Known != 3 || shared.Empty != 1 || len(report.Viewers) != 2 {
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
			client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
				return pollResponse(200, fmt.Sprintf(`{"open":[{"id":7,"outcome":"open","path":"/mnt/flodni-real/fixture-0","size":%d,"last_read_end":999,"ahead_bytes":0}]}`, capacitySize)), nil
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
		// make progress, but A finishes before even the second poll.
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
		client.Transport = pollTransport(func(*http.Request) (*http.Response, error) {
			return pollResponse(200, fmt.Sprintf(`{"open":[{"id":7,"outcome":"open","path":"/mnt/flodni-real/file","size":%d,"last_read_end":999,"ahead_bytes":0}]}`, capacitySize)), nil
		})
		sought := make(chan struct{}, 2)
		sought <- struct{}{}
		sought <- struct{}{}
		summary := sharedSummary{Phase: "baseline"}
		window, err := summary.observe(t.Context(), nil, client, "file", sought, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sharedEvidence(readers, window); err == nil || err.Error() != "shared polls outside viewer window" {
			t.Fatalf("baseline polls outlasted viewer A: %v", err)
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
	polls := capacitySpan{reader.reads[capacityPrefix].end, reader.reads[capacityReads-1].end}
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
		{polls.start.Add(-time.Nanosecond), polls.end},
		{polls.start, polls.end.Add(time.Nanosecond)},
		{polls.end, polls.start},
	} {
		for _, scan := range []capacitySpan{{}, window} {
			if _, err := sharedEvidence(readers, sharedWindow{polls: bad, scan: scan}); err == nil {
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
	body := fmt.Sprintf(`{"open":[{"id":7,"outcome":"open","path":"/mnt/flodni-real/file","size":%d,"last_read_end":999,"ahead_bytes":0}]}`, capacitySize)
	for _, change := range [][2]string{
		{"file", "other"}, {"999", "0"}, {"999", fmt.Sprint(capacitySize)}, {"999", "null"},
		{"\":0}", "\":-1}"}, {"\":0}", "\":0,\"ahead_bytes\":12}"},
		{"\":0}", "\":" + fmt.Sprint(capacitySize) + "}"}, {"\":0}", "\":0},{}"},
	} {
		var s sharedSummary
		if err := s.sample([]byte(strings.Replace(body, change[0], change[1], 1)), "file"); err == nil {
			t.Errorf("accepted %+v", change)
		}
	}
}
