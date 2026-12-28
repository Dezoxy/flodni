package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
)

const (
	playTimingName = "playback-failure-timing.json"
	playTimingSize = 8 << 10
)

type dashboardFailureTiming struct {
	Schema    int       `json:"schema"`
	Incidents []*[4]any `json:"incidents"`
}

// Preserve the order of the already filtered incident list, including
// duplicates in the same minute. No new identifier or index is needed.
func dashboardTiming(rows []playHistoryIncident) *dashboardFailureTiming {
	var out *dashboardFailureTiming
	for n, i := range rows {
		if t := i.timing; t != nil && i.validTiming() {
			if out == nil {
				out = &dashboardFailureTiming{Schema: 1, Incidents: make([]*[4]any, len(rows))}
			}
			row := &[4]any{t.FirstMS, t.LastMS, t.Phase, nil}
			if t.RecoveryMS != nil {
				row[3] = *t.RecoveryMS
			}
			out.Incidents[n] = row
		}
	}
	return out
}

func (t *playFailureTiming) valid() bool {
	if t == nil {
		return true
	}
	if t.FirstMS < 0 || t.LastMS < t.FirstMS || t.LastMS > playHistoryTimeLimit ||
		t.RecoveryMS != nil && (*t.RecoveryMS < 0 || *t.RecoveryMS > playHistoryTimeLimit) {
		return false
	}
	switch t.Phase {
	case "early":
		return t.FirstMS <= seekStallWindow.Milliseconds()
	case "playback", "unknown":
		return t.FirstMS >= seekStallWindow.Milliseconds()
	case "after_seek":
		return true
	}
	return false
}

func (i playHistoryIncident) validTiming() bool {
	t := i.timing
	return t == nil || t.valid() && i.Failures > 0 && (i.Failures > 1 || t.FirstMS == t.LastMS) &&
		(t.RecoveryMS == nil || i.Outcome == "served")
}

type playTimingCheckpoint struct {
	Schema    int                  `json:"schema"`
	History   string               `json:"history_sha256"`
	Incidents []*playFailureTiming `json:"incidents"`
}

func historyDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// Never attach a subset. Even identical incident lists may have different
// daily counts. Only a canonical, well-formed old checkpoint can be stale.
func restoreTiming(raw, primary []byte, state *playHistoryState) bool {
	var saved playTimingCheckpoint
	if json.Unmarshal(raw, &saved) != nil || saved.Schema != 1 || saved.Incidents == nil ||
		len(saved.Incidents) > playHistoryIncidentLimit || len(saved.History) != sha256.Size*2 {
		return false
	}
	digest, err := hex.DecodeString(saved.History)
	if err != nil || hex.EncodeToString(digest) != saved.History {
		return false
	}
	canonical, err := json.Marshal(saved)
	if err != nil || !bytes.Equal(raw, canonical) {
		return false
	}
	for _, t := range saved.Incidents {
		if !t.valid() {
			return false
		}
	}
	if saved.History != historyDigest(primary) {
		return true
	}
	if len(saved.Incidents) != len(state.Incidents) {
		return false
	}
	for n, i := range state.Incidents {
		i.timing = saved.Incidents[n]
		if !i.validTiming() {
			return false
		}
	}
	for n, t := range saved.Incidents {
		state.Incidents[n].timing = t
	}
	return true
}

// Only the primary writer publishes, after a successful history save. A
// single pending snapshot replaces any earlier pending one. Disk delays
// and failures here cannot stall the next original checkpoint.
type playTimingWriter struct {
	pending chan playTimingCheckpoint
	done    chan struct{}
}

func startTimingWriter(root *os.Root, primary []byte, state *playHistoryState, write playHistoryWrite) *playTimingWriter {
	previous, err := readPlayHistoryFile(root, playTimingName, playTimingSize)
	if err != nil || previous != nil && !restoreTiming(previous, primary, state) {
		return nil
	}
	w := &playTimingWriter{make(chan playTimingCheckpoint, 1), make(chan struct{})}
	go func() {
		defer close(w.done)
		for next := range w.pending {
			if previous == nil && !next.hasTiming() {
				continue
			}
			raw, err := json.Marshal(next)
			current, readErr := readPlayHistoryFile(root, playTimingName, playTimingSize)
			if err != nil || len(raw) > playTimingSize || readErr != nil || !bytes.Equal(current, previous) ||
				write(root, playTimingName, raw, 0600) != nil {
				return
			}
			previous = raw
		}
	}()
	return w
}

func (c playTimingCheckpoint) hasTiming() bool {
	for _, t := range c.Incidents {
		if t != nil {
			return true
		}
	}
	return false
}

func (w *playTimingWriter) publish(primary []byte, rows []playHistoryIncident) {
	if w == nil {
		return
	}
	next := playTimingCheckpoint{1, historyDigest(primary), make([]*playFailureTiming, len(rows))}
	for n, i := range rows {
		next.Incidents[n] = i.timing
	}
	select {
	case <-w.pending:
	default:
	}
	w.pending <- next
}

func (w *playTimingWriter) close() {
	if w != nil {
		close(w.pending)
		<-w.done
	}
}
