package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"syscall"
	"time"
)

const (
	playHistoryName = "playback-history.json"
	playHistorySize = 32 << 10
)

func (d playHistoryTally) valid() bool {
	for _, n := range [...]int64{d.Attempts, d.FailedStart, d.Interrupted, d.Served,
		d.Short, d.Recovered, d.Eligible, d.Stalled, d.Failures, d.Stalls} {
		if n < 0 || n > playHistoryCountLimit {
			return false
		}
	}
	failed := d.FailedStart + d.Interrupted + d.Recovered
	return d.Attempts > 0 && d.Attempts == d.FailedStart+d.Interrupted+d.Served+d.Short &&
		d.Recovered <= d.Served && d.Failures >= failed && (d.Failures == 0) == (failed == 0) &&
		d.Eligible <= d.Attempts && d.Stalled <= d.Eligible && d.Stalled <= d.Stalls &&
		(d.Stalled == 0) == (d.Stalls == 0) && d.StallMS >= 0 && d.StallMS <= playHistoryTimeLimit &&
		(d.Stalls > 0 || d.StallMS == 0)
}

// A clipped day can have additional plays only if the residual counts
// could describe real attempts, including the separate stall denominator.
func (d playHistoryTally) covers(i playHistoryTally) bool {
	rest := playHistoryTally{
		Attempts: d.Attempts - i.Attempts, FailedStart: d.FailedStart - i.FailedStart,
		Interrupted: d.Interrupted - i.Interrupted, Served: d.Served - i.Served, Short: d.Short - i.Short,
		Recovered: d.Recovered - i.Recovered, Eligible: d.Eligible - i.Eligible, Stalled: d.Stalled - i.Stalled,
		Failures: d.Failures - i.Failures, Stalls: d.Stalls - i.Stalls, StallMS: d.StallMS - i.StallMS,
	}
	return rest == (playHistoryTally{}) || rest.valid()
}

func (s playHistoryState) valid(now time.Time) bool {
	if s.Schema != 1 || s.Daily == nil || s.Incidents == nil ||
		len(s.Daily) > playHistoryDayLimit || len(s.Incidents) > playHistoryIncidentLimit {
		return false
	}
	validDay := func(day string) bool {
		at, err := time.Parse(time.DateOnly, day)
		return err == nil && !at.After(now)
	}
	if s.Clipped != "" && !validDay(s.Clipped) {
		return false
	}
	for n, d := range s.Daily {
		if !validDay(d.Day) || !playRelease.MatchString(d.Release) || !d.valid() ||
			n > 0 && comparePlayDays(s.Daily[n-1], d) >= 0 {
			return false
		}
	}
	var sums [playHistoryDayLimit]playHistoryTally
	for n, i := range s.Incidents {
		at, err := time.Parse(playHistoryMinute, i.Minute)
		e := playHistoryEvent{i.Outcome, i.Failures, i.Stalls, i.StallMS, i.Eligible, nil}
		if err != nil || i.Minute != at.Format(playHistoryMinute) || at.After(now) || !e.valid() || i.Failures == 0 && i.Stalls == 0 ||
			n > 0 && s.Incidents[n-1].Minute > i.Minute {
			return false
		}
		index, found := slices.BinarySearchFunc(s.Daily, playHistoryDay{Day: i.Minute[:10], Release: i.Release}, comparePlayDays)
		if !found {
			return false
		}
		sums[index].add(e)
	}
	for index, d := range s.Daily {
		i := sums[index]
		if !d.covers(i) {
			return false
		}
		// Days newer than the last truncation must retain every incident.
		if d.Day > s.Clipped && (d.FailedStart != i.FailedStart || d.Interrupted != i.Interrupted ||
			d.Recovered != i.Recovered || d.Stalled != i.Stalled || d.Stalls != i.Stalls ||
			d.Failures != i.Failures || d.StallMS != i.StallMS) {
			return false
		}
	}
	return true
}

// The state directory must not allow other users to replace our target.
// Pin its identity and reject links, FIFOs, foreign ownership and loose modes.
func openPlayHistoryRoot(dir string) (*os.Root, error) {
	// The configured root is trusted. The state directory itself must be
	// owned by this process, both before and after pinning its descriptor.
	trusted := func(info os.FileInfo) bool {
		st, ok := info.Sys().(*syscall.Stat_t)
		return ok && info.IsDir() && st.Uid == uint32(os.Geteuid()) && info.Mode().Perm()&0022 == 0
	}
	before, err := os.Lstat(dir)
	if err != nil || !trusted(before) {
		return nil, os.ErrInvalid
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err != nil || !os.SameFile(before, info) || !trusted(info) {
		_ = root.Close()
		return nil, os.ErrInvalid
	}
	return root, nil
}

func readPlayHistory(root *os.Root) ([]byte, error) {
	return readPlayHistoryFile(root, playHistoryName, playHistorySize)
}

func readPlayHistoryFile(root *os.Root, name string, limit int64) ([]byte, error) {
	before, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	private := func(info os.FileInfo) bool {
		st, ok := info.Sys().(*syscall.Stat_t)
		return ok && info.Mode() == 0600 && st.Nlink == 1 && st.Uid == uint32(os.Geteuid()) &&
			info.Size() > 0 && info.Size() <= limit
	}
	if err != nil || !private(before) {
		return nil, os.ErrInvalid
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !os.SameFile(before, info) || !private(info) {
		return nil, os.ErrInvalid
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) != info.Size() {
		return nil, os.ErrInvalid
	}
	return raw, nil
}

// This private sidecar is machine-generated only. Require its exact encoding
// to reject duplicate, omitted, case-folded and unknown fields at every level.
func decodePlayHistory(raw []byte, now time.Time) (playHistoryState, bool) {
	var state playHistoryState
	if json.Unmarshal(raw, &state) != nil || !state.valid(now) {
		return playHistoryState{}, false
	}
	canonical, err := json.Marshal(state)
	return state, err == nil && bytes.Equal(canonical, raw)
}
