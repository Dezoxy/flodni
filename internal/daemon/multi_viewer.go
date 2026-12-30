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
	if files != 1 || (rule != ruleBasename && rule != rulePathMap) {
		return 0
	}
	for _, entry := range entries {
		if entry.path != path && filepath.Base(entry.path) == filepath.Base(path) {
			return 0
		}
	}
	return id
}

// All access under PlaybackState.mu. Keep stopped IDs too, so a duplicate
// stop cannot remove another viewer. Count unidentified departures without
// pretending to know which named viewer left.
type viewerReceipt struct {
	id      uint64
	at      time.Time
	stopped bool
}

type viewerEvidence struct {
	receipts   []viewerReceipt
	unassigned []time.Time // anonymous departures, oldest receipt first
	departed   bool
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
	if id != 0 && !e.recordViewer(id, at) {
		return
	}
	if play && (len(e.unassigned) == 0 || at.After(e.unassigned[len(e.unassigned)-1])) {
		e.departed = false
	}
}

func (e *viewerEvidence) recordViewer(id uint64, at time.Time) bool {
	v := viewerReceipt{id: id, at: at}
	oldest := 0
	for i, r := range e.receipts {
		if r.id == id {
			if !at.After(r.at) {
				return false
			}
			e.receipts[i] = v
			return true
		}
		if r.at.Before(e.receipts[oldest].at) {
			oldest = i
		}
	}
	if len(e.receipts) < maxViewerEvidence {
		e.receipts = append(e.receipts, v)
	} else if at.After(e.receipts[oldest].at) {
		e.receipts[oldest] = v
	} else {
		return false
	}
	return true
}

func (e *viewerEvidence) preserve(id uint64, at time.Time, multipleReaders, newerPlay bool) bool {
	for i, r := range e.receipts {
		// A resume also confirms a viewer without advancing SessionStart.
		if !r.stopped && at.Before(r.at) {
			newerPlay = true
		}
		if r.id != id || at.Sub(r.at) >= viewerLifetime {
			continue
		}
		if r.stopped || at.Before(r.at) {
			return true
		}
		// Consume this receipt even when a newer play protects the file.
		// The same two open handles cannot veto the final stop twice.
		e.receipts[i] = viewerReceipt{id: id, at: at, stopped: true}
		keep := e.active(at) > 0 || newerPlay || multipleReaders && !e.departed
		e.departed = true
		return keep
	}
	// An anonymous single-player stop retains its original semantics.
	// A later identified or independently observed player is protected.
	before := e.active(at)
	if before > 1 {
		// Even a delayed stop can account for an earlier viewer while
		// another viewer's newer play or resume keeps the file open.
		e.anonymousStop(at)
	} else if newerPlay && (id != 0 || before > 0 || multipleReaders) {
		return true
	} else if !multipleReaders || e.departed {
		return false
	}
	e.departed = true
	return true
}

func (ps *PlaybackState) multipleViewers() bool {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	return ps.IsHealthy && !ps.IsStopped && ps.viewers.active(time.Now()) > 1
}
