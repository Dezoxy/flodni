package daemon

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestSubtitlePassParallelStatusOverlappingWaits(t *testing.T) {
	for _, test := range []struct {
		name, firstName, secondName, highest string
		first, second                        error
	}{
		{
			name: "same reason", first: subtitlePassBusy, second: subtitlePassBusy,
			firstName: "playback", secondName: "playback", highest: "playback",
		},
		{
			name: "higher priority starts first", first: subtitlePassBusy, second: subtitlePassImportBusy,
			firstName: "playback", secondName: "import", highest: "playback",
		},
		{
			name: "higher priority starts second", first: subtitlePassImportBusy, second: subtitlePassBusy,
			firstName: "import", secondName: "playback", highest: "playback",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSubtitlePassSchedule()
				start := func(reason error) (context.CancelFunc, <-chan error) {
					ctx, cancel := context.WithCancel(t.Context())
					done := make(chan error, 1)
					go func() {
						done <- s.wait(ctx, 0, false, subtitlePassWaitNone, func() error { return reason })
					}()
					synctest.Wait()
					return cancel, done
				}
				cancelFirst, firstDone := start(test.first)
				defer cancelFirst()
				time.Sleep(20 * time.Millisecond)
				cancelSecond, secondDone := start(test.second)
				defer cancelSecond()
				if got := s.status().Waiting; got != test.highest {
					t.Errorf("overlapping waits show %q, want %q", got, test.highest)
				}

				time.Sleep(30 * time.Millisecond)
				cancelFirst()
				if err := <-firstDone; !errors.Is(err, context.Canceled) {
					t.Fatalf("first wait returned %v", err)
				}
				if got := s.status().Waiting; got != test.secondName {
					t.Errorf("remaining wait shows %q, want %q", got, test.secondName)
				}

				time.Sleep(10 * time.Millisecond)
				cancelSecond()
				if err := <-secondDone; !errors.Is(err, context.Canceled) {
					t.Fatalf("second wait returned %v", err)
				}
				status := s.status()
				if status.Waiting != "" {
					t.Errorf("all waits ended, still showing %q", status.Waiting)
				}
				wantCount := map[string]int64{test.firstName: 1}
				wantMS := map[string]int64{test.firstName: 50}
				wantCount[test.secondName]++
				wantMS[test.secondName] += 40
				for reason, count := range wantCount {
					if status.Waits[reason] != count || status.WaitMS[reason] != wantMS[reason] {
						t.Errorf("%s wait accounting, got count=%d ms=%d want count=%d ms=%d",
							reason, status.Waits[reason], status.WaitMS[reason], count, wantMS[reason])
					}
				}
			})
		})
	}
}

func TestSubtitlePassParallelRateUpdatesWhileWakeOrCooldownBlocks(t *testing.T) {
	for _, test := range []struct {
		name, waitName string
		wake           bool
		cooldown       int
		permit         bool
	}{
		{name: "wake spacing", waitName: "wake_rate", wake: true},
		{name: "retry cooldown", waitName: "retry", cooldown: subtitlePassWaitRetry},
		{name: "refused wake grant", wake: true, permit: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := newSubtitlePassSchedule()
				if err := s.permitPiece(subtitleLocalPieceBytes, false); err != nil {
					t.Fatal(err)
				}
				start := time.Now()
				s.nextWake = start.Add(subtitlePassWakeSpacing)
				s.steady.Store(true)
				if test.permit {
					if err := s.permitPiece(1, test.wake); !errors.Is(err, errSubtitlePassWaitWake) {
						t.Fatalf("wake grant returned %v", err)
					}
				} else {
					notBefore := start
					if test.cooldown != subtitlePassWaitNone {
						notBefore = start.Add(subtitlePassRetryDelay)
					}
					reason, _, err := s.waitReason(start, 1, test.wake, test.cooldown, notBefore, func() error { return nil })
					if err != nil || subtitlePassWaitNames[reason] != test.waitName {
						t.Fatalf("wait reason = %q, err=%v", subtitlePassWaitNames[reason], err)
					}
				}

				time.Sleep(time.Second)
				if got := s.piece.Tokens(); got != subtitlePassViewingRate {
					t.Fatalf("tokens refilled during steady playback = %.0f, want %d", got, subtitlePassViewingRate)
				}
			})
		})
	}
}
