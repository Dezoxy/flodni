package daemon

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/torr"
	"flodni/internal/library"
	"flodni/internal/promtext"
)

type probeTestStore struct {
	err             error
	superseded      bool
	reads, failures int
}

func (s *probeTestStore) RecordSwarmRead(string, time.Time) error {
	s.reads++
	return s.err
}
func (s *probeTestStore) RecordProbeFailure(context.Context, string, string, time.Time, time.Time) (bool, error) {
	s.failures++
	return !s.superseded, s.err
}

func TestSwarmProbeVerdict(t *testing.T) {
	const mib = 1 << 20
	item := library.Item{Hash: strings.Repeat("a", 40), FileIndex: 2, Size: 9 * mib}
	verified := torr.ProbeRead{Bytes: mib, Verified: true, Progress: true}
	for _, tt := range []struct {
		name    string
		read    torr.ProbeRead
		err     error
		elapsed time.Duration
		want    string
	}{
		{"fresh", verified, nil, time.Second, "served/verified"},
		{"cache only", torr.ProbeRead{Cached: true}, nil, 0, "inconclusive/cached"},
		{"unverified", torr.ProbeRead{Bytes: mib}, nil, 0, "inconclusive/unverified"},
		{"wrong file", torr.ProbeRead{}, torr.ErrProbeFile, 0, "inconclusive/invalid"},
		{"slow setup", torr.ProbeRead{}, context.DeadlineExceeded, 0, "inconclusive/unavailable"},
		{"early", torr.ProbeRead{}, context.DeadlineExceeded, 25*time.Second - 1, "inconclusive/unavailable"},
		{"local error", torr.ProbeRead{}, io.ErrUnexpectedEOF, 25 * time.Second, "inconclusive/unavailable"},
		{"short", torr.ProbeRead{Bytes: 10}, context.DeadlineExceeded, 25 * time.Second, "inconclusive/partial"},
		{"progress", torr.ProbeRead{Progress: true}, context.DeadlineExceeded, 25 * time.Second, "inconclusive/partial"},
		{"no peers", torr.ProbeRead{}, context.DeadlineExceeded, 25 * time.Second, "failed/no_peers"},
		{"stalled", torr.ProbeRead{Peers: 1}, context.DeadlineExceeded, 25 * time.Second, "failed/timeout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var store probeTestStore
			now := time.Now()
			p := swarmProbe{store: &store, now: func() time.Time { return now },
				wake: func(_ context.Context, h string) error {
					if h != item.Hash {
						t.Fatal("wrong wake target")
					}
					now = now.Add(30 * time.Second) // must not count towards failure floor
					return nil
				},
				read: func(ctx context.Context, it library.Item, off int64, b []byte) (torr.ProbeRead, error) {
					if it.FileIndex != 2 || off != 4*mib || len(b) != mib {
						t.Fatalf("probe file=%d off=%d bytes=%d", it.FileIndex, off, len(b))
					}
					now = now.Add(30*time.Second + tt.elapsed) // engine setup cannot count as a read
					tt.read.ReadTime = tt.elapsed
					return tt.read, tt.err
				}}
			got := p.run(t.Context(), item)
			if got.Outcome+"/"+got.Reason != tt.want || (store.reads == 1) != (got.Outcome == "served") || (store.failures == 1) != (got.Outcome == "failed") {
				t.Fatalf("got %+v, store %+v; want %s", got, store, tt.want)
			}
		})
	}
}

func TestSwarmProbeNeverCondemnsOnCancellationOrStoreFailure(t *testing.T) {
	item := library.Item{Hash: strings.Repeat("b", 40), FileIndex: 1, Size: 500}
	store := &probeTestStore{}
	now := time.Now()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := swarmProbe{store: store, now: func() time.Time { return now }, wake: func(context.Context, string) error { return native.ErrNotStored }}
	if got := p.run(ctx, item); got.Reason != "not_stored" {
		t.Fatal(got)
	}
	p.wake = func(context.Context, string) error { return nil }
	p.read = func(_ context.Context, _ library.Item, off int64, b []byte) (torr.ProbeRead, error) {
		if off != 0 || len(b) != 500 {
			t.Fatalf("unexpected range %d+%d", off, len(b))
		}
		now = now.Add(25 * time.Second)
		return torr.ProbeRead{ReadTime: 25 * time.Second}, context.DeadlineExceeded
	}
	store.superseded = true
	if got := p.run(ctx, item); got.Outcome != "inconclusive" {
		t.Fatal(got)
	}
	store.superseded = false
	store.err = errors.New("write failed")
	if got := p.run(ctx, item); got.Reason != "store_error" {
		t.Fatal(got)
	}
	p.read = func(context.Context, library.Item, int64, []byte) (torr.ProbeRead, error) {
		return torr.ProbeRead{Bytes: 500, Verified: true, Progress: true}, nil
	}
	if got := p.run(ctx, item); got.Reason != "store_error" {
		t.Fatal(got)
	}
	p.read = func(context.Context, library.Item, int64, []byte) (torr.ProbeRead, error) {
		cancel()
		now = now.Add(25 * time.Second)
		return torr.ProbeRead{ReadTime: 25 * time.Second}, context.DeadlineExceeded
	}
	if got := p.run(ctx, item); got.Reason != "canceled" || store.failures != 2 || store.reads != 1 {
		t.Fatalf("got %+v, writes %+v", got, store)
	}
	p.store = nil
	if got := p.run(t.Context(), item); got.Reason != "store_error" {
		t.Fatal(got)
	}
}

func TestSwarmProbeMetrics(t *testing.T) {
	var metrics probeMetrics
	metrics.observe(library.ProbeResult{Outcome: "failed", Reason: "timeout"}, 25*time.Second)
	var w promtext.Writer
	metrics.collect(&w)
	if err := promtext.Lint(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		`flodni_swarm_probes_total{outcome="failed",reason="timeout"} 1`,
		`flodni_swarm_probes_total{outcome="served",reason="verified"} 0`,
		`flodni_swarm_probe_duration_seconds_sum{outcome="failed"} 25`,
	} {
		if !strings.Contains(string(w.Bytes()), s+"\n") {
			t.Errorf("missing %s", s)
		}
	}
}

func TestRepairProbeVerifiesTheResidentFilePath(t *testing.T) {
	item := library.Item{FileIndex: 2, Path: "pack/episode-02.mkv", Size: 1 << 20}
	files := []library.TorrentFile{
		{Index: 2, Path: "pack/episode-01.mkv", Length: item.Size},
		{Index: 3, Path: item.Path, Length: item.Size},
	}
	if probeFileMatches(item, files) {
		t.Fatal("repair probe accepted a different, same-size episode")
	}
	files[0].Path = item.Path
	if !probeFileMatches(item, files) {
		t.Fatal("repair probe refused the exact resident file")
	}
}

func TestRepairProbeDoesNotWriteReleaseReadability(t *testing.T) {
	const mib = 1 << 20
	item := library.Item{Hash: strings.Repeat("a", 40), FileIndex: 2, Size: 9 * mib}
	for _, delivered := range []bool{false, true} {
		store := &probeTestStore{}
		p := swarmProbe{
			store: store, now: time.Now, verificationOnly: true,
			wake: func(context.Context, string) error { return nil },
			read: func(context.Context, library.Item, int64, []byte) (torr.ProbeRead, error) {
				if delivered {
					return torr.ProbeRead{Bytes: mib, Verified: true, Progress: true}, nil
				}
				return torr.ProbeRead{ReadTime: sessionVerdictFloor}, context.DeadlineExceeded
			},
		}
		result := p.run(context.Background(), item)
		if (result.Outcome == "served") != delivered || store.reads != 0 || store.failures != 0 {
			t.Fatalf("delivered=%t: result=%+v reads=%d failures=%d", delivered, result, store.reads, store.failures)
		}
	}
}

func TestStoredWakeProbe(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason string
	}{{native.ErrStoreUnavailable, "store_error"}, {native.ErrInvalidRecord, "invalid"}} {
		store := &probeTestStore{}
		p := swarmProbe{store: store, now: time.Now, wake: func(context.Context, string) error { return tc.err }}
		got := p.run(t.Context(), library.Item{Hash: strings.Repeat("c", 40), FileIndex: 1, Size: 500})
		if got.Outcome != "inconclusive" || got.Reason != tc.reason || store.failures != 0 || store.reads != 0 {
			t.Errorf("got %+v, reads=%d failures=%d", got, store.reads, store.failures)
		}
	}
}
