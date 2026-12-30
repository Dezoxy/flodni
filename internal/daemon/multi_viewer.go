package daemon

import (
	"encoding/json"
	"hash/maphash"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	viewerLifetime    = 4 * time.Hour
	maxViewerEvidence = 16
)

var (
	viewerSeed                = maphash.MakeSeed()
	multiViewerStopsPreserved atomic.Int64
	multiViewerFills          atomic.Int64
)

// Player labels are optional display metadata and cannot establish
// identity. Keep only a process-local fingerprint, even when labels are off.
type viewerPlayer struct {
	label webhookPlayer
	id    uint64
}

func (p *viewerPlayer) UnmarshalJSON(raw []byte) error {
	*p = viewerPlayer{}
	if len(raw) > 4096 {
		return nil
	}
	var fields struct {
		UUID string `json:"uuid"`
	}
	if json.Unmarshal(raw, &fields) == nil {
		p.id = viewerID(fields.UUID)
	}
	return p.label.UnmarshalJSON(raw)
}

func viewerID(id string) uint64 {
	if id == "" || len(id) > 256 || strings.TrimSpace(id) != id {
		return 0
	}
	return maphash.String(viewerSeed, id)
}

func exactViewer(id uint64, path string, rule, files int, entries []exactMatchEntry) uint64 {
	if files != 1 || (rule != ruleBasename && rule != rulePathMap) || !uniqueViewerPath(path, entries) {
		return 0
	}
	return id
}

func uniqueViewerPath(path string, entries []exactMatchEntry) bool {
	for _, entry := range entries {
		if entry.path != path && filepath.Base(entry.path) == filepath.Base(path) {
			return false
		}
	}
	return true
}

// Guarded by PlaybackState.mu or, before Open, earlyPlexStarts.mu.
// Keep stopped IDs so duplicate stops cannot remove another viewer.
// Count unidentified departures without assigning them to a player.
type viewerReceipt struct {
	id      uint64
	at      time.Time
	stopped bool
}

type viewerEvidence struct {
	receipts      []viewerReceipt
	anonymousPlay time.Time   // SessionStart also includes named players who have left
	unassigned    []time.Time // anonymous departures, oldest receipt first
	// Reusing the same handles cannot protect another departure.
	readersThrough time.Time
}

func (e *viewerEvidence) active(now time.Time) int {
	// A delayed stop may already have newer owners. Include them in the
	// count, but never charge a departure against a later confirmation.
	cutoff := now.Add(-viewerLifetime)
	count := 0
	for _, r := range e.receipts {
		if !r.stopped && r.at.After(cutoff) {
			count++
		}
	}
	// Each later stop can match all the candidates of the earlier ones.
	// Reserve the narrowest choices first, one receipt per departure.
	used := 0
	for _, stop := range e.unassigned {
		eligible := 0
		for _, r := range e.receipts {
			if !r.stopped && r.at.After(cutoff) && !r.at.After(stop) {
				eligible++
			}
		}
		if eligible > used {
			used++
		}
	}
	return count - used
}

func (e *viewerEvidence) anonymousStop(at time.Time) {
	// With at most 16 receipts, only the 16 newest stops can matter.
	if len(e.unassigned) < maxViewerEvidence {
		e.unassigned = append(e.unassigned, at)
	} else if at.After(e.unassigned[0]) {
		e.unassigned[0] = at
	}
	slices.SortFunc(e.unassigned, time.Time.Compare)
}

func (e *viewerEvidence) record(id uint64, at time.Time, play bool) {
	if id != 0 {
		e.merge(viewerReceipt{id: id, at: at})
	} else if play && at.After(e.anonymousPlay) {
		e.anonymousPlay = at
	}
}

// A final stop clears the session, but an older play or resume can still
// be resolving. Keep only the bounded stop receipts on this playback state.
func (e *viewerEvidence) finish(now time.Time) {
	cutoff := now.Add(-viewerLifetime)
	*e = viewerEvidence{receipts: slices.DeleteFunc(e.receipts, func(r viewerReceipt) bool {
		return !r.stopped || !r.at.After(cutoff)
	})}
}

func (e *viewerEvidence) stoppedSince(id uint64, at time.Time) bool {
	for _, r := range e.receipts {
		if r.id == id && r.stopped && !at.After(r.at) && time.Since(r.at) < viewerLifetime {
			return true
		}
	}
	return false
}

// A stop can finish before the player's first confirmation, even when
// another viewer keeps the session alive. Never replace a newer play.
func (e *viewerEvidence) rememberStop(id uint64, at time.Time) {
	if id != 0 && time.Since(at) < viewerLifetime {
		e.merge(viewerReceipt{id: id, at: at, stopped: true})
	}
}

func (e *viewerEvidence) merge(v viewerReceipt) {
	oldest := 0
	for i, r := range e.receipts {
		if r.id == v.id {
			if v.at.After(r.at) || v.stopped && v.at.Equal(r.at) {
				e.receipts[i] = v
			}
			return
		}
		if r.at.Before(e.receipts[oldest].at) {
			oldest = i
		}
	}
	if len(e.receipts) < maxViewerEvidence {
		e.receipts = append(e.receipts, v)
	} else if (!v.stopped || e.receipts[oldest].stopped) && v.at.After(e.receipts[oldest].at) {
		// A stop for an unknown player must not displace a known owner.
		e.receipts[oldest] = v
	}
}

func (e *viewerEvidence) markDeparture(at, newestReader time.Time) {
	if at.After(e.readersThrough) {
		e.readersThrough = at
	}
	// A delayed stop may already see a handle opened after its receipt.
	if newestReader.After(e.readersThrough) {
		e.readersThrough = newestReader
	}
}

func (e *viewerEvidence) preserve(id uint64, at time.Time, multipleReaders bool, newestReader time.Time) bool {
	newerAnonymousPlay := e.anonymousPlay.After(at)
	freshReaders := multipleReaders && (e.readersThrough.IsZero() || newestReader.After(e.readersThrough))
	newerPlay := newerAnonymousPlay
	for i, r := range e.receipts {
		// A resume also confirms a viewer without advancing SessionStart.
		if !r.stopped && at.Before(r.at) {
			newerPlay = true
		}
		if r.id != id || at.Sub(r.at) >= viewerLifetime {
			continue
		}
		if at.Before(r.at) {
			return true
		}
		if r.stopped {
			if !e.readersThrough.IsZero() || newerAnonymousPlay || e.active(at) > 0 {
				return true
			}
			// An earlier session's stop cannot veto the only anonymous
			// replay. Apply the ordinary reader check below.
			break
		}
		// active accounts for newer named viewers, including those
		// already covered by an anonymous departure.
		e.receipts[i] = viewerReceipt{id: id, at: at, stopped: true}
		if e.active(at) > 0 || newerAnonymousPlay {
			// This departure needs no proof from a later Open.
			e.markDeparture(at, time.Time{})
			return true
		}
		e.markDeparture(at, newestReader)
		return freshReaders
	}
	// An anonymous single-player stop retains its original semantics.
	// A later identified or independently observed player is protected.
	if !e.anonymousPlay.After(at) {
		e.anonymousPlay = time.Time{}
	}
	before := e.active(at)
	if before > 1 {
		// Even a delayed stop can account for an earlier viewer while
		// another viewer's newer play or resume keeps the file open.
		e.anonymousStop(at)
		e.markDeparture(at, time.Time{})
		return true
	} else if newerPlay && (id != 0 || before > 0 || multipleReaders) {
		return true
	} else if !freshReaders {
		return false
	}
	e.markDeparture(at, newestReader)
	return true
}

func (ps *PlaybackState) multipleViewers() bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.IsHealthy && !ps.IsStopped && ps.viewers.active(time.Now()) > 1
}
