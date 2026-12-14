package daemon

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"testing"

	"flodni/internal/gostorm/torr"
)

type testSubtitlePeerLayout struct{}

const testPeerPieceBytes = 4

func (testSubtitlePeerLayout) PieceRange(off, n int64) (int64, int64, int64, bool) {
	first := off / testPeerPieceBytes
	last := (off + n - 1) / testPeerPieceBytes
	return first, last, (last - first + 1) * testPeerPieceBytes, off >= 0 && n > 0
}

func (testSubtitlePeerLayout) PieceBytes(int64) int64 { return testPeerPieceBytes }

func (testSubtitlePeerLayout) PieceSection(index int64) (int64, int64, bool) {
	return index * testPeerPieceBytes, testPeerPieceBytes, index >= 0
}

func (testSubtitlePeerLayout) ReadAtVerified(ctx context.Context, dst []byte, off int64, read func(context.Context, int, int64, int64, []byte) (int, error)) (int, error) {
	n, err := read(ctx, 1, 16, off, dst)
	if err != nil || n != len(dst) {
		return 0, torr.ErrStoredPieceUnavailable
	}
	return n, nil
}

type testSubtitlePeerSource struct {
	data       string
	resident   map[int64]bool
	trace      *[]string
	rx         int64
	meter      bool
	closed     bool
	generation <-chan struct{}
	trigger    func(ctx context.Context, index int64) (bool, error)
}

func (s *testSubtitlePeerSource) ReadResident(dst []byte, off int64) bool {
	end := off + int64(len(dst))
	if off < 0 || end > int64(len(s.data)) {
		return false
	}
	for i := off; i < end; i++ {
		if !s.resident[i/testPeerPieceBytes] {
			return false
		}
	}
	copy(dst, s.data[off:end])
	return true
}
func (s *testSubtitlePeerSource) TriggerPiece(ctx context.Context, index int64) (bool, error) {
	*s.trace = append(*s.trace, "demand")
	if s.trigger != nil {
		return s.trigger(ctx, index)
	}
	s.resident[index] = true
	s.rx += testPeerPieceBytes
	return true, nil
}
func (s *testSubtitlePeerSource) Generation() <-chan struct{} { return s.generation }
func (s *testSubtitlePeerSource) Current() bool               { return !s.closed }
func (s *testSubtitlePeerSource) PayloadBytes() (int64, bool) {
	return s.rx, s.meter && s.Current()
}
func (s *testSubtitlePeerSource) FinalPayloadBytes() (int64, bool) {
	return s.rx, s.meter
}

func testPeerPlanReader(t *testing.T, trace *[]string) (*subtitlePeerReader, *testSubtitlePeerSource) {
	t.Helper()
	data := "abcdefghijklmnop"
	source := &testSubtitlePeerSource{data: data, resident: map[int64]bool{}, trace: trace, meter: true}
	layout := testSubtitlePeerLayout{}
	r := &subtitlePeerReader{
		local:  subtitleLocalReader{ctx: t.Context(), key: subtitleFileKey{size: int64(len(data))}, stored: layout},
		layout: layout,
		open: func() (subtitlePeerSource, error) {
			*trace = append(*trace, "open")
			return source, nil
		},
		controls: subtitlePeerPassControls{
			reserve: func(size int64, _ bool, _ int64, _ bool) error {
				if size != testPeerPieceBytes {
					t.Fatalf("reserved %d, want exact piece size %d", size, testPeerPieceBytes)
				}
				*trace = append(*trace, "reserve")
				return nil
			},
			wake: func(ctx context.Context, wake func(context.Context) (<-chan struct{}, error)) error {
				_, err := wake(ctx)
				return err
			},
		},
	}
	return r, source
}

func TestSubtitlePeerPassReservesBeforeWakeAndOnlyRequestsAMissingPiece(t *testing.T) {
	var trace []string
	r, source := testPeerPlanReader(t, &trace)
	live := false
	r.open = func() (subtitlePeerSource, error) {
		trace = append(trace, "open")
		if !live {
			return nil, torr.ErrStoredPeerNotLive
		}
		return source, nil
	}
	r.wake = func(context.Context) (<-chan struct{}, error) {
		trace = append(trace, "wake")
		live = true
		source.generation = make(chan struct{})
		return source.generation, nil
	}
	r.local.candidate = func(_ context.Context, _ int, _, off int64, dst []byte) (int, error) {
		if off >= testPeerPieceBytes {
			return 0, io.EOF
		}
		return copy(dst, source.data[off:]), nil
	}

	out := make([]byte, 6)
	if n, err := r.ReadAt(out, 2); n != 6 || err != nil || string(out) != "cdefgh" {
		t.Fatalf("local and peer split: n=%d err=%v data=%q", n, err, out)
	}
	if n, err := r.ReadAt(out[:1], 5); n != 1 || err != nil || out[0] != 'f' {
		t.Fatalf("repeat resident range: n=%d err=%v data=%q", n, err, out[:1])
	}
	delete(source.resident, 1)
	if n, err := r.ReadAt(out[:1], 5); n != 0 || !errors.Is(err, torr.ErrStoredPieceUnavailable) {
		t.Fatalf("evicted attempted piece: n=%d err=%v", n, err)
	}
	if want := []string{"open", "reserve", "wake", "open", "demand"}; !reflect.DeepEqual(trace, want) {
		t.Fatalf("operations=%v, want %v", trace, want)
	}
	if observed, unknown := r.observation(); observed != testPeerPieceBytes || unknown {
		t.Fatalf("observed=%d unknown=%v", observed, unknown)
	}
}

func TestSubtitlePeerPassDoesNotDemandOnRefusedBudgetColdOrWakeFailure(t *testing.T) {
	for _, name := range []string{"budget", "cold", "wake failure"} {
		t.Run(name, func(t *testing.T) {
			var trace []string
			r, _ := testPeerPlanReader(t, &trace)
			wantErr := errors.New("owner budget")
			r.open = func() (subtitlePeerSource, error) {
				trace = append(trace, "open")
				return nil, torr.ErrStoredPeerNotLive
			}
			policy, cold := context.WithCancel(t.Context())
			defer cold()
			r.policy = policy
			r.controls.reserve = func(int64, bool, int64, bool) error {
				trace = append(trace, "reserve")
				switch name {
				case "budget":
					return wantErr
				case "cold":
					cold()
				}
				return nil
			}
			r.wake = func(context.Context) (<-chan struct{}, error) {
				trace = append(trace, "wake")
				return nil, wantErr
			}
			if name == "cold" {
				wantErr = subtitleWarmPolicy
			}
			out := []byte{0xff}
			if n, err := r.ReadAt(out, 0); n != 0 || !errors.Is(err, wantErr) || out[0] != 0 {
				t.Fatalf("failed range: n=%d err=%v data=%v", n, err, out)
			}
			want := []string{"open", "reserve"}
			if name == "wake failure" {
				want = append(want, "wake")
			}
			if !reflect.DeepEqual(trace, want) {
				t.Fatalf("operations=%v, want %v", trace, want)
			}
			if observed, unknown := r.observation(); observed != 0 || unknown {
				t.Fatalf("no demand: observed=%d unknown=%v", observed, unknown)
			}
		})
	}
}

func TestSubtitlePeerPassPreservesLifecycleBusyAcrossParserFallback(t *testing.T) {
	var trace []string
	r, _ := testPeerPlanReader(t, &trace)
	r.open = func() (subtitlePeerSource, error) {
		trace = append(trace, "open")
		return nil, torr.ErrStoredPeerNotLive
	}
	r.wake = func(context.Context) (<-chan struct{}, error) {
		trace = append(trace, "wake")
		return nil, torr.ErrTorrentLifecycleBusy
	}
	if p, attempt, err := r.plan(); p != nil || attempt != (subtitlePeerAttempt{}) ||
		!errors.Is(err, torr.ErrTorrentLifecycleBusy) {
		t.Fatalf("plan after a refused wake: projection=%v attempt=%+v err=%v", p, attempt, err)
	}
	if n, err := r.ReadAt(make([]byte, 1), 8); n != 0 || !errors.Is(err, torr.ErrTorrentLifecycleBusy) {
		t.Fatalf("subsequent read retried after refusal: n=%d err=%v", n, err)
	}
	if want := []string{"open", "reserve", "wake"}; !reflect.DeepEqual(trace, want) {
		t.Fatalf("operations=%v, want %v", trace, want)
	}
}

func TestSubtitlePeerPassAccountsForAbortedDemandAndMeterLoss(t *testing.T) {
	for _, meter := range []bool{false, true} {
		var trace []string
		r, source := testPeerPlanReader(t, &trace)
		source.rx = 300
		ctx, cancel := context.WithCancel(t.Context())
		r.local.ctx = ctx
		source.trigger = func(context.Context, int64) (bool, error) {
			source.rx += 2
			source.meter = meter
			cancel()
			return true, context.Canceled
		}
		out := []byte{0xff}
		if n, err := r.ReadAt(out, 0); n != 0 || !errors.Is(err, context.Canceled) || out[0] != 0 {
			t.Fatalf("canceled range: n=%d err=%v data=%v", n, err, out)
		}
		observed, unknown := r.observation()
		if meter && (observed != 2 || unknown) || !meter && (observed != 0 || !unknown) {
			t.Fatalf("meter=%v, observed=%d unknown=%v", meter, observed, unknown)
		}
	}
}

func TestSubtitlePeerPassAccountsForClosedSourceWithoutAnotherGrant(t *testing.T) {
	for _, received := range []int64{0, 3} {
		var trace []string
		r, source := testPeerPlanReader(t, &trace)
		source.rx = 300
		source.trigger = func(context.Context, int64) (bool, error) {
			source.closed = true
			source.rx += received
			return true, torr.ErrStoredPieceUnavailable
		}
		if plan, attempt, err := r.plan(); plan != nil || attempt != (subtitlePeerAttempt{Observed: received, Issued: true, UsedLive: true}) ||
			!errors.Is(err, torr.ErrStoredPieceUnavailable) {
			t.Fatalf("closed source: plan=%v attempt=%+v err=%v", plan, attempt, err)
		}
		if _, err := r.ReadAt(make([]byte, 1), 8); !errors.Is(err, torr.ErrStoredPieceUnavailable) {
			t.Fatalf("different piece after closure: %v", err)
		}
		if want := []string{"open", "reserve", "demand"}; !reflect.DeepEqual(trace, want) {
			t.Fatalf("operations=%v, want %v", trace, want)
		}
	}
}

func TestSubtitlePeerPassCanFinishLocallyWithoutAnyAdmission(t *testing.T) {
	data, _ := subtitleViewFixture(t)
	reader := &subtitlePeerReader{local: subtitleLocalReader{
		ctx: t.Context(),
		key: subtitleFileKey{size: int64(len(data))},
		resident: func(_ string, _ int, _ int64, off int64, dst []byte) bool {
			return copy(dst, data[off:]) == len(dst)
		},
	}}
	projection, attempt, err := reader.plan()
	if projection == nil || attempt != (subtitlePeerAttempt{}) || err != nil {
		t.Fatalf("local plan = %v, attempt=%+v err=%v", projection, attempt, err)
	}
}

func TestSubtitlePeerPassRefusesBeyondPieceBudget(t *testing.T) {
	var trace []string
	r, source := testPeerPlanReader(t, &trace)
	source.data = string(bytes.Repeat([]byte{0x61}, 5*testPeerPieceBytes))
	r.local.key.size = int64(len(source.data))
	out := make([]byte, len(source.data))
	n, err := r.ReadAt(out, 0)
	if n != 0 || !errors.Is(err, errSubtitleLocalBudget) || !bytes.Equal(out, make([]byte, len(out))) {
		t.Fatalf("out-of-budget read: n=%d err=%v data=%q", n, err, out)
	}
	if observed, unknown := r.observation(); observed != subtitleLocalPieceLimit*testPeerPieceBytes || unknown {
		t.Fatalf("observed=%d unknown=%v", observed, unknown)
	}
}

func TestSubtitlePeerPassReportsObservedBeforeNextGrant(t *testing.T) {
	var trace []string
	r, _ := testPeerPlanReader(t, &trace)
	var snapshots []int64
	r.controls.reserve = func(_ int64, willWake bool, observed int64, unknown bool) error {
		if willWake || unknown {
			t.Fatalf("unexpected grant flags: cold=%v unknown=%v", willWake, unknown)
		}
		snapshots = append(snapshots, observed)
		trace = append(trace, "reserve")
		return nil
	}
	r.controls.check = func(context.Context) error {
		trace = append(trace, "check")
		return nil
	}
	if n, err := r.ReadAt(make([]byte, 2), testPeerPieceBytes-1); n != 2 || err != nil {
		t.Fatalf("read across pieces: n=%d err=%v", n, err)
	}
	if want := []int64{0, testPeerPieceBytes}; !reflect.DeepEqual(snapshots, want) {
		t.Fatalf("pre-grant snapshots = %v, want %v", snapshots, want)
	}
	if want := []string{"open", "reserve", "check", "demand", "reserve", "check", "demand"}; !reflect.DeepEqual(trace, want) {
		t.Fatalf("operations=%v, want %v", trace, want)
	}
}

func TestSubtitlePeerPassRefusesReplacementAfterWake(t *testing.T) {
	var trace []string
	r, source := testPeerPlanReader(t, &trace)
	opened := false
	r.open = func() (subtitlePeerSource, error) {
		if !opened {
			return nil, torr.ErrStoredPeerNotLive
		}
		return source, nil
	}
	source.generation = make(chan struct{})
	r.wake = func(context.Context) (<-chan struct{}, error) {
		opened = true
		return make(chan struct{}), nil
	}
	r.controls.reserve = func(_ int64, willWake bool, observed int64, unknown bool) error {
		if !willWake || observed != 0 || unknown {
			t.Fatalf("cold grant flags=%v %d %v", willWake, observed, unknown)
		}
		trace = append(trace, "reserve")
		return nil
	}
	plan, attempt, err := r.plan()
	if plan != nil || attempt != (subtitlePeerAttempt{}) || !errors.Is(err, torr.ErrStoredPieceUnavailable) {
		t.Fatalf("replacement after wake: plan=%v attempt=%+v err=%v", plan, attempt, err)
	}
	if want := []string{"reserve"}; !reflect.DeepEqual(trace, want) {
		t.Fatalf("operations=%v, want %v", trace, want)
	}
}

func TestSubtitlePeerPassChecksColdLifecycleBeforeDebit(t *testing.T) {
	var trace []string
	r, _ := testPeerPlanReader(t, &trace)
	r.open = func() (subtitlePeerSource, error) {
		trace = append(trace, "open")
		return nil, torr.ErrStoredPeerNotLive
	}
	r.canWake = func() bool {
		trace = append(trace, "preflight")
		return false
	}
	r.wake = func(context.Context) (<-chan struct{}, error) {
		t.Error("busy preflight started a wake")
		return nil, nil
	}
	if p, attempt, err := r.plan(); p != nil || attempt != (subtitlePeerAttempt{}) ||
		!errors.Is(err, torr.ErrTorrentLifecycleBusy) {
		t.Fatalf("plan after a refused preflight: projection=%v attempt=%+v err=%v", p, attempt, err)
	}
	if want := []string{"open", "preflight"}; !reflect.DeepEqual(trace, want) {
		t.Fatalf("operations=%v, want %v", trace, want)
	}
}

func TestSubtitlePeerPassPreservesIdleCommitBeforeOrAfterGrant(t *testing.T) {
	for _, afterGrant := range []bool{false, true} {
		name := "before grant"
		if afterGrant {
			name = "after grant"
		}
		t.Run(name, func(t *testing.T) {
			var trace []string
			reader, source := testPeerPlanReader(t, &trace)
			want := []string{"open"}
			if afterGrant {
				source.trigger = func(context.Context, int64) (bool, error) {
					return false, torr.ErrTorrentLifecycleBusy
				}
				want = append(want, "reserve", "demand")
			} else {
				reader.open = func() (subtitlePeerSource, error) {
					trace = append(trace, "open")
					return nil, torr.ErrTorrentLifecycleBusy
				}
			}
			plan, attempt, err := reader.plan()
			if plan != nil || attempt != (subtitlePeerAttempt{}) || !errors.Is(err, torr.ErrTorrentLifecycleBusy) {
				t.Fatalf("idle commitment was lost: plan=%v attempt=%+v err=%v", plan, attempt, err)
			}
			if _, err := reader.ReadAt(make([]byte, 1), 8); !errors.Is(err, torr.ErrTorrentLifecycleBusy) {
				t.Fatalf("fallback read ignored idle commitment: %v", err)
			}
			if !reflect.DeepEqual(trace, want) {
				t.Fatalf("operations=%v, want %v", trace, want)
			}
		})
	}
}
