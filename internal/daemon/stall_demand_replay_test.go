package daemon

import (
	"testing"
	"time"

	"github.com/anacrolix/torrent"
)

// Capture the value, not just the pointer. Only two samples of the same
// registered pump can tell us anything about motion during this read.
type demandPumpSample struct {
	pump *NativePumpState
	off  int64
}

func sampleDemandPump(path string) demandPumpSample {
	ps := pumpStateFor(path)
	if ps == nil {
		return demandPumpSample{}
	}
	return demandPumpSample{ps, ps.pumpOff.Load()}
}

func (a demandPumpSample) motionTo(b demandPumpSample) string {
	switch {
	case a.pump == nil && b.pump == nil:
		return "absent"
	case a.pump == nil:
		return "appeared"
	case b.pump == nil:
		return "removed"
	case a.pump != b.pump:
		return "replaced"
	case b.off > a.off:
		return "advanced"
	case b.off < a.off:
		return "retreated"
	default:
		return "still"
	}
}

// The two-second wait is synthetic. Only this test samples at entry. The
// usual read accounting obtains the actual origin after the wait.
func TestStallDemandReplay(t *testing.T) {
	const (
		off    = 500 * stallMiB
		absent = -1
		behind = stallOriginPumpBehind
		ahead  = stallOriginSwarm
		none   = stallOriginNoPump
	)
	for _, tc := range []struct {
		name               string
		from, to           int64
		replace, refetched bool
		role, cause        int
		start, finish      int
		motion             string
	}{
		{name: "stationary", from: off - 1, to: off - 1, role: stallRolePrimary, cause: stallCausePlayback,
			start: behind, finish: behind, motion: "still"},
		{name: "advancing but behind", from: off - stallMiB, to: off - 1, role: stallRolePrimary, cause: stallCausePlayback,
			start: behind, finish: behind, motion: "advanced"},
		{name: "exactly at demand", from: off - 1, to: off, role: stallRoleSecond, cause: stallCausePlayback,
			start: behind, finish: behind, motion: "advanced"},
		{name: "one byte ahead", from: off, to: off + 1, role: stallRolePrimary, cause: stallCausePlayback,
			start: behind, finish: ahead, motion: "advanced"},
		{name: "already ahead", from: off + 1, to: off + 1, role: stallRolePrimary, cause: stallCausePlayback,
			start: ahead, finish: ahead, motion: "still"},
		{name: "back at demand on seek", from: off + 1, to: off, role: stallRoleSecond, cause: stallCauseSeek,
			start: ahead, finish: behind, motion: "retreated"},
		{name: "registered at zero", from: 0, to: 0, role: stallRoleSecond, cause: stallCausePlayback,
			start: behind, finish: behind, motion: "still"},
		{name: "no pump", from: absent, to: absent, role: stallRoleSecond, cause: stallCausePlayback,
			start: none, finish: none, motion: "absent"},
		{name: "new pump", from: absent, to: off + 1, role: stallRoleSecond, cause: stallCausePlayback,
			start: none, finish: ahead, motion: "appeared"},
		{name: "pump removed", from: off, to: absent, role: stallRolePrimary, cause: stallCausePlayback,
			start: behind, finish: none, motion: "removed"},
		{name: "replacement ahead", from: off, to: off + 1, replace: true, role: stallRolePrimary, cause: stallCausePlayback,
			start: behind, finish: ahead, motion: "replaced"},
		{name: "replacement at same cursor", from: off, to: off, replace: true, role: stallRoleSecond, cause: stallCausePlayback,
			start: behind, finish: behind, motion: "replaced"},
		{name: "refetch takes precedence", from: off, to: off + 1, refetched: true, role: stallRolePrimary, cause: stallCausePlayback,
			start: behind, finish: stallOriginEvicted, motion: "advanced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock := stallEnv(t)
			s.fileIndex = 3
			active := sessionActivePeers
			sessionActivePeers = func(string) int { return 0 }
			t.Cleanup(func() { sessionActivePeers = active })
			asks := stubRefetched(t, tc.refetched)
			stubStallPeers(t, torrent.StallPeers{}, false)
			h := &MkvHandle{path: s.path}
			h.isPrimaryHandle.Store(tc.role == stallRolePrimary)
			if tc.cause == stallCauseSeek {
				stallRead(srcRACacheHit, time.Millisecond, 0)
			}
			if tc.from != absent {
				setPump(t, s.path, tc.from)
			}

			began := ttffNow()
			s.readBegin()
			before := sampleDemandPump(s.path)
			// Compare only the cursor at entry. No bytes have returned yet.
			start := stallOriginOf(s.path, "", 0, off, 0, 0)
			*clock = began.Add(slow / 2)
			switch {
			case tc.to == absent:
				app.activePumps.Delete(s.path)
			case before.pump == nil || tc.replace:
				setPump(t, s.path, tc.to)
			default:
				before.pump.pumpOff.Store(tc.to)
			}
			if s.inflight.Load() != 1 || s.stallCount.Load() != 0 || len(*asks) != 0 {
				t.Fatal("expected one pending read with no completed stall or refetch lookup")
			}
			*clock = began.Add(slow)
			after := sampleDemandPump(s.path)
			ttffRead(s.path, srcFetchBlock, ttffNow().Sub(began), int(stallMiB), off, stallRoleOf(h, false))
			s.readEnd()

			if got := before.motionTo(after); got != tc.motion {
				t.Errorf("pump motion = %s, want %s", got, tc.motion)
			}
			if start != tc.start {
				t.Errorf("at entry = %s, want %s", stallOriginNames[start], stallOriginNames[tc.start])
			}
			if len(*asks) != 1 || !(*asks)[0].at.Equal(began) {
				t.Errorf("refetch window = %v, want one check since %v", *asks, began)
			}
			got := keepaliveCounters.stalls[0][tc.cause][tc.finish][tc.role].Load()
			if p, k := stallCounts(); p+k != 1 || got != 1 {
				t.Errorf("playback=%d seek=%d, want one %s/%s/%s", p, k,
					stallCauseNames[tc.cause], stallOriginNames[tc.finish], stallRoleNames[tc.role])
			}
		})
	}
}
