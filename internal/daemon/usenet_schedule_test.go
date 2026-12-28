package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"flodni/internal/apiauth"
)

var (
	schedA = strings.Repeat("a", 64)
	schedB = strings.Repeat("b", 64)
	schedC = strings.Repeat("c", 64)
)

type scheduleFixture struct {
	dir     string
	at      time.Time
	s       *checkSchedule
	busy    atomic.Bool
	calls   []string
	failure error
}

func scheduledFixture(t *testing.T) *scheduleFixture {
	t.Helper()
	f := &scheduleFixture{dir: t.TempDir(), at: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.start(t)
	return f
}
func (f *scheduleFixture) start(t *testing.T) {
	t.Helper()
	s := &checkSchedule{
		gate: new(sync.Mutex), now: func() time.Time { return f.at }, busy: f.busy.Load,
		known:   func(id string) bool { return id != strings.Repeat("f", 64) },
		missing: errors.New("missing"), check: func(ctx context.Context, id string) error {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("no deadline")
			}
			f.calls = append(f.calls, id)
			return f.failure
		}}
	s.open(f.dir)
	t.Cleanup(s.close)
	f.at = f.at.Add(time.Second)
	f.s = s
}
func (f *scheduleFixture) renew(t *testing.T, ids ...string) {
	t.Helper()
	if got := f.s.replace(f.at, ids); got != 204 {
		t.Fatalf("renewal returned %d", got)
	}
}

func TestScheduleRotation(t *testing.T) {
	f := scheduledFixture(t)
	tick := func() { f.s.tick(t.Context()) }
	tick()
	f.renew(t, schedB, schedA)
	f.busy.Store(true)
	tick()
	f.busy.Store(false)
	f.s.gate.Lock()
	tick()
	f.s.gate.Unlock()
	if len(f.calls) != 0 {
		t.Fatal("busy, empty or playback check ran")
	}
	tick()
	f.at = f.at.Add(time.Hour - time.Nanosecond)
	f.renew(t, schedA, schedB)
	tick()
	f.at = f.at.Add(time.Nanosecond)
	tick()
	if !slices.Equal(f.calls, []string{schedA, schedB}) {
		t.Fatal("wrong tie or hourly gate")
	}
	f.at = f.at.Add(5*time.Hour - time.Nanosecond)
	tick()
	if len(f.calls) != 2 {
		t.Fatal("early reuse")
	}
	f.at = f.at.Add(time.Nanosecond)
	tick()
	f.at = f.at.Add(time.Hour)
	f.renew(t, schedA, schedB, schedC)
	tick()
	f.at = f.at.Add(time.Hour)
	tick()
	if !slices.Equal(f.calls, []string{schedA, schedB, schedA, schedC, schedB}) {
		t.Fatal("did not prefer never checked, then oldest")
	}
	f.at = f.at.Add(23 * time.Hour)
	tick()
	if len(f.calls) != 5 {
		t.Fatal("lease survived expiry")
	}
}

func TestScheduleRestart(t *testing.T) {
	f := scheduledFixture(t)
	f.renew(t, schedA)
	f.s.tick(t.Context())
	base := f.at
	f.s.close()
	f.start(t)
	f.renew(t, schedB)
	f.s.tick(t.Context())
	if len(f.calls) != 1 {
		t.Fatal("restart reset global limit")
	}
	f.s.close()
	f.start(t)
	f.at = base.Add(time.Hour)
	f.s.tick(t.Context())
	if len(f.calls) != 1 {
		t.Fatal("restored links")
	}
	f.renew(t, schedA, schedB)
	f.s.tick(t.Context())
	f.at = base.Add(6*time.Hour - time.Nanosecond)
	f.s.tick(t.Context())
	if !slices.Equal(f.calls, []string{schedA, schedB}) {
		t.Fatal("restart reset release cooldown")
	}
	f.at = f.at.Add(time.Nanosecond)
	f.s.tick(t.Context())
	if len(f.calls) != 3 {
		t.Fatal("did not resume at six hours")
	}
	f.s.close()
	f.at = base.Add(time.Hour)
	f.start(t)
	if f.s.ready.Load() {
		t.Fatal("accepted future evidence after restart")
	}
}

func TestScheduleOutage(t *testing.T) {
	f := scheduledFixture(t)
	f.renew(t, schedA, schedB, schedC)
	base := f.at
	f.failure = errors.New("temporary")
	for hour := 0; hour <= 14; hour++ {
		f.at = base.Add(time.Duration(hour) * time.Hour)
		if hour == 12 {
			f.failure = f.s.missing
		}
		if hour == 13 {
			f.failure = nil
		}
		f.s.tick(t.Context())
	}
	if f.s.failed.Load() != 3 || f.s.absent.Load() != 1 || f.s.available.Load() != 2 || !slices.Equal(f.calls, []string{schedA, schedB, schedC, schedA, schedB, schedC}) {
		t.Fatal("wrong backoff, classification or recovery")
	}
}

func TestScheduleRequest(t *testing.T) {
	f := scheduledFixture(t)
	scopes, err := apiauth.ParseScopes("library")
	if err != nil {
		t.Fatal(err)
	}
	request := func(body string, auth bool, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/library/nzb/check/schedule", strings.NewReader(body))
		if auth {
			req = req.WithContext(apiauth.WithIdentity(req.Context(), apiauth.Identity{Scopes: scopes}))
		}
		rec := httptest.NewRecorder()
		f.s.handle(rec, req)
		if rec.Code != want || rec.Header().Get("Cache-Control") != "no-store" || strings.Contains(rec.Body.String(), schedA) {
			t.Fatalf("got %d want %d", rec.Code, want)
		}
	}
	body := func(at time.Time, ids []string) string {
		data, err := json.Marshal(map[string]any{"observed_at": at.UTC(), "ids": ids})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	valid := body(f.at, []string{schedA})
	request(valid, false, 403)
	request(valid, true, 204)
	ids := make([]string, 257)
	for i := range ids {
		ids[i] = fmt.Sprintf("%064x", i)
	}
	f.at = f.at.Add(time.Minute)
	replace := body(f.at, []string{schedB})
	for _, bad := range []string{"", "null", "{}", replace + " {}", replace + strings.Repeat(" ", 20<<10), body(f.at, nil), body(f.at, []string{schedB, schedB}), body(f.at, []string{strings.ToUpper(schedB)}), body(f.at, ids), strings.Replace(replace, "ids", "IDS", 1), `{"ids":[],` + replace[1:], `{"unknown":0,` + replace[1:]} {
		request(bad, true, 400)
	}
	request(body(f.at, []string{schedB, strings.Repeat("f", 64)}), true, 404)
	request(body(f.at.Add(time.Second), ids[:1]), true, 409)
	request(body(f.at.Add(-6*time.Minute), ids[:1]), true, 409)
	request(valid, true, 409)
	f.s.tick(t.Context())
	if !slices.Equal(f.calls, []string{schedA}) {
		t.Fatal("bad replacement displaced earlier lease")
	}
	request(body(f.at, ids[:256]), true, 204)
	f.at = f.at.Add(time.Second)
	request(body(f.at, []string{}), true, 204)
	request(replace, true, 409)
	f.at = f.at.Add(2 * time.Hour)
	f.s.tick(t.Context())
	if len(f.calls) != 1 {
		t.Fatal("older evidence reactivated a cleared snapshot")
	}
}

func TestScheduleCancellation(t *testing.T) {
	for _, why := range []string{"shutdown", "playback", "deadline", "withdrawal", "expiry"} {
		t.Run(why, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := scheduledFixture(t)
				f.renew(t, schedA)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				entered := make(chan struct{})
				f.s.check = func(ctx context.Context, id string) error {
					close(entered)
					<-ctx.Done()
					return ctx.Err()
				}
				go f.s.tick(ctx)
				<-entered
				if f.s.gate.TryLock() {
					t.Fatal("manual gate available during scheduled check")
				}
				f.s.tick(ctx)
				switch why {
				case "shutdown":
					cancel()
				case "playback":
					f.busy.Store(true)
					time.Sleep(time.Second)
				case "deadline":
					time.Sleep(120 * time.Second)
				case "withdrawal":
					f.s.mu.Lock()
					f.at = f.at.Add(time.Second)
					f.s.mu.Unlock()
					f.renew(t, schedB)
				case "expiry":
					f.s.mu.Lock()
					f.at = f.at.Add(24 * time.Hour)
					f.s.mu.Unlock()
					time.Sleep(time.Second)
				}
				synctest.Wait()
				if !f.s.gate.TryLock() {
					t.Fatal("check was not cancelled")
				}
				f.s.gate.Unlock()
				if (why == "deadline") != (f.s.failed.Load() == 1) || f.s.failed.Load()+f.s.interrupted.Load() != 1 {
					t.Fatal("wrong cancellation outcome")
				}
			})
		})
	}
}

func TestScheduleUnsafeEvidence(t *testing.T) {
	for _, mode := range []string{"missing", "corrupt", "linked", "loose", "changed", "temp", "directory", "clock", "locked"} {
		t.Run(mode, func(t *testing.T) {
			f := scheduledFixture(t)
			f.renew(t, schedA, schedB)
			f.s.tick(t.Context())
			f.at = f.at.Add(2 * time.Hour)
			path := filepath.Join(f.dir, scheduleDir, scheduleFile)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "missing":
				must(os.Remove(path))
			case "corrupt":
				must(os.WriteFile(path, []byte("null"), 0600))
			case "linked":
				must(os.Link(path, path+".link"))
			case "loose":
				must(os.Chmod(path, 0644))
			case "changed":
				must(os.WriteFile(path, []byte("{}"), 0600))
			case "temp":
				must(os.Symlink(path, path+".tmp"))
			case "directory":
				must(os.Rename(filepath.Dir(path), filepath.Dir(path)+".old"))
			case "clock":
				f.at = f.at.Add(-3 * time.Hour)
			case "locked":
				f.start(t)
			}
			f.s.tick(t.Context())
			if f.s.ready.Load() || len(f.calls) != 1 {
				t.Fatal("unsafe evidence remained usable")
			}
		})
	}
}

func TestSchedulePeriodic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := scheduledFixture(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go f.s.run(ctx)
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		if f.s.available.Load() != 0 {
			t.Fatal("worker started without a list")
		}
		f.renew(t, schedA)
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		if f.s.available.Load() != 0 {
			t.Fatal("renewal acted as a manual check")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if f.s.available.Load() != 1 {
			t.Fatal("worker missed first eligible check")
		}
		cancel()
		synctest.Wait()
	})
}

func TestScheduleNearExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := scheduledFixture(t)
		f.renew(t, schedA)
		f.at = f.at.Add(24*time.Hour - time.Second)
		f.s.check = func(ctx context.Context, id string) error {
			<-ctx.Done()
			return ctx.Err()
		}
		go f.s.tick(t.Context())
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		if f.s.interrupted.Load() != 1 || f.s.backoff != 0 {
			t.Fatal("lease expiry counted as a provider outage")
		}
	})
}

func TestScheduleLedgerBound(t *testing.T) {
	f := scheduledFixture(t)
	for i := range maxScheduleHistory {
		f.s.ledger.attempts[fmt.Sprintf("%064x", i)] = f.at.Add(-time.Duration(i+1) * time.Hour).UnixNano()
	}
	f.renew(t, schedA)
	f.s.check = func(context.Context, string) error {
		raw, err := os.ReadFile(filepath.Join(f.dir, scheduleDir, scheduleFile))
		var attempts map[string]int64
		if err != nil || json.Unmarshal(raw, &attempts) != nil || attempts[schedA] != f.at.UnixNano() || len(attempts) != maxScheduleHistory || attempts[fmt.Sprintf("%064x", maxScheduleHistory-1)] != 0 {
			t.Fatal("attempt was not reserved before the sweep")
		}
		f.calls = append(f.calls, schedA)
		return nil
	}
	f.s.tick(t.Context())
	if len(f.calls) != 1 {
		t.Fatal("no sweep")
	}
	f.s.close()
	f.start(t)
	if !f.s.ready.Load() {
		t.Fatal("a full history could not be restored")
	}
}

func TestScheduleHistoryRefusal(t *testing.T) {
	for _, bad := range []string{"", "null", "[]", `{"invalid":1}`, `{"` + schedA + `":0}`, `{"` + schedA + `":1,"` + schedB + `":2}`, `{"` + schedA + `":1,"` + schedA + `":2}`, strings.Repeat(" ", 49<<10)} {
		f := scheduledFixture(t)
		f.s.close()
		path := filepath.Join(f.dir, scheduleDir, scheduleFile)
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		f.start(t)
		if f.s.ready.Load() {
			t.Fatal("invalid cooldown permitted scheduling")
		}
	}
}

func TestScheduleDisabledAndMethod(t *testing.T) {
	f := scheduledFixture(t)
	for _, tc := range []struct {
		s    *checkSchedule
		want int
	}{{nil, 404}, {f.s, 405}} {
		rec := httptest.NewRecorder()
		tc.s.handle(rec, httptest.NewRequest("GET", "/", nil))
		if rec.Code != tc.want || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("wrong opt-in or method gate")
		}
	}
}

func TestScheduleExpiryDuringLookup(t *testing.T) {
	f := scheduledFixture(t)
	f.renew(t, schedA)
	f.at = f.at.Add(24*time.Hour - time.Second)
	f.s.known = func(string) bool {
		if f.s.ledger.latest != 0 { // the final lookup after the durable reservation
			f.at = f.at.Add(2 * time.Second)
		}
		return true
	}
	f.s.tick(t.Context())
	if len(f.calls) != 0 || f.s.interrupted.Load() != 1 {
		t.Fatal("late lookup allowed an expired lease to dispatch")
	}
}

func TestScheduleEarlyShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := scheduledFixture(t)
		f.renew(t, schedA)
		cancelled, release := make(chan struct{}), make(chan struct{})
		f.s.check = func(ctx context.Context, id string) error {
			<-ctx.Done()
			close(cancelled)
			<-release
			return ctx.Err()
		}
		f.s.startWorker()
		synctest.Wait()
		time.Sleep(time.Minute)
		synctest.Wait()
		f.s.shutdown()
		synctest.Wait()
		select {
		case <-cancelled:
		default:
			close(release)
			t.Fatal("shutdown waited until provider close to cancel")
		}
		if f.s.replace(f.at.Add(time.Second), nil) != 503 {
			close(release)
			t.Fatal("accepted a snapshot during shutdown")
		}
		joined := make(chan struct{})
		go func() { f.s.close(); close(joined) }()
		synctest.Wait()
		select {
		case <-joined:
			close(release)
			t.Fatal("closed before the worker returned")
		default:
		}
		close(release)
		<-joined
		if f.s.interrupted.Load() != 1 {
			t.Fatal("shutdown lost the interruption")
		}
	})
}
