package retention

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"flodni/internal/usenet"
)

const (
	batchCount = 50
	batchBytes = 32 << 20
)

type absence struct {
	File  stamp
	First int64
}

// Decode at most the maximum admissible orphan set before allocating
// more map entries. An overfull or malformed ledger never supplies age.
type observations map[string]absence

func (a *observations) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*a = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return errUnsafe
	}
	out := make(observations)
	for dec.More() {
		if len(out) >= maxCatalogEntries/4 {
			return errUnsafe
		}
		token, err := dec.Token()
		id, ok := token.(string)
		if err != nil || !ok || !validID(id) {
			return errUnsafe
		}
		var entry absence
		if dec.Decode(&entry) != nil {
			return errUnsafe
		}
		out[id] = entry
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return errUnsafe
	}
	*a = out
	return nil
}

type history []sample

func (h *history) UnmarshalJSON(data []byte) error {
	if len(data) > 1024 {
		return errUnsafe
	}
	return json.Unmarshal(data, (*[]sample)(h))
}

type ledger struct {
	Version  int
	Catalog  identity
	Roots    [3]identity
	Prefix   string
	Baseline int
	Day      int64
	Reserved Total
	Last     int64
	Absent   observations
	Samples  history
}

type record struct {
	Ledger   ledger
	Checksum string
}

// Detect accidental corruption of a timestamp or daily budget as well
// as malformed JSON. This private file is never accepted from a caller.
func (l ledger) record() record {
	data, _ := json.Marshal(l) // Only integers, booleans and strings.
	return record{l, fmt.Sprintf("%x", sha256.Sum256(data))}
}

func readLedger(d *os.File) (ledger, error) {
	empty := ledger{Version: 1}
	if d == nil {
		return empty, nil
	}
	var saved record
	err := readJSON(d, stateFile, stateLimit, &saved)
	if errors.Is(err, os.ErrNotExist) {
		remaining := maxCatalogEntries
		err := eachName(context.Background(), d, &remaining, func(name string) error {
			if !interruptedWrite(d, name) {
				return errUnsafe
			}
			return nil
		})
		if err == nil {
			return empty, nil
		}
		return ledger{}, errUnsafe
	}
	l := saved.Ledger
	if err != nil || l.Version != 1 || l.record().Checksum != saved.Checksum || l.Day < 0 || l.Last < 0 ||
		!l.Reserved.valid() || l.Reserved.Count > batchCount || l.Reserved.Bytes > batchBytes ||
		l.Baseline < 0 || l.Baseline > maxCatalogEntries || len(l.Samples) > 8 {
		return ledger{}, errUnsafe
	}
	var previous int64
	for _, s := range l.Samples {
		if s.At <= previous || s.At > l.Last/int64(time.Second) || s.Bytes < 0 || s.Bytes > usenet.MaxCatalogQuotaBytes {
			return ledger{}, errUnsafe
		}
		previous = s.At
	}
	for id, a := range l.Absent {
		if !validID(id) || a.First <= 0 || a.First > l.Last || !validID(a.File.Digest) ||
			a.File.Size < 1 || a.File.Size > usenet.MaxNZBBytes {
			return ledger{}, errUnsafe
		}
	}
	return l, nil
}

// Persist this invalidation before scanning, including on an interrupted
// apply. Retain the mass-loss baseline and every reservation for today.
func (l ledger) invalidated() ledger {
	// Keep the clock high-water mark across failures and rollbacks.
	l.Absent = nil
	l.Samples = nil
	return l
}

func (l ledger) observe(r *Report, catalog identity, refs references, o Options, entries map[string]stamp, held map[string]hold) (ledger, []string, error) {
	l.Catalog, l.Roots, l.Prefix = catalog, refs.Roots, o.TargetPrefix
	now := r.AsOf.UnixNano()
	if now < l.Last || now-l.Last > int64(36*time.Hour) {
		l = l.invalidated()
	}
	day := r.AsOf.Unix() / 86400
	if day > l.Day {
		l.Day = day
		l.Reserved = Total{}
	}
	absent := make(map[string]absence)
	var eligible []string
	for id, s := range entries {
		r.Active = r.Active.plus(s.total())
		if refs.IDs[id] {
			r.Referenced = r.Referenced.plus(s.total())
			continue
		}
		r.Unlinked = r.Unlinked.plus(s.total())
		// Count readmissions in the snapshot, but never age or reserve a
		// second copy. A rollback is not evidence for future removals.
		if _, protected := held[id]; protected || o.Mode == "restore" {
			continue
		}
		a, ok := l.Absent[id]
		if !ok || a.File != s {
			a = absence{s, now}
		}
		if len(absent) >= maxCatalogEntries/4 {
			return ledger{}, nil, errUnsafe
		}
		absent[id] = a
		if now-a.First >= int64(o.GraceDays)*int64(24*time.Hour) {
			eligible = append(eligible, id)
			r.Eligible = r.Eligible.plus(s.total())
		}
	}
	if o.Mode != "restore" && (r.Unlinked.Count*4 > r.Active.Count || 4*refs.LibraryCount < 3*l.Baseline) {
		return ledger{}, nil, errUnsafe
	}
	if now >= l.Last {
		baseline := refs.LibraryCount
		if o.Mode == "restore" {
			baseline = max(l.Baseline, baseline)
		}
		l.Absent, l.Last, l.Baseline = absent, now, baseline
	}
	slices.Sort(eligible)
	return l, eligible, nil
}

// Reserve the entire batch before its first rename. A crash can spend
// unused capacity for one UTC day, never grant a second batch.
func (l *ledger) reserve(ids []string) []string {
	var batch []string
	for _, id := range ids {
		next := l.Reserved.plus(l.Absent[id].File.total())
		if next.Count > batchCount || next.Bytes > batchBytes {
			break
		}
		l.Reserved = next
		batch = append(batch, id)
	}
	return batch
}
