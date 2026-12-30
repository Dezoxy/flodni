// Package retention implements offline, reversible Usenet manifest quarantine.
package retention

import (
	"errors"
	"os"
	"time"

	"flodni/internal/usenet"
)

type Total struct {
	Count int64 `json:"count"`
	Bytes int64 `json:"bytes"`
}

func (n Total) plus(m Total) Total  { return Total{n.Count + m.Count, n.Bytes + m.Bytes} }
func (n Total) minus(m Total) Total { return Total{n.Count - m.Count, n.Bytes - m.Bytes} }
func (n Total) valid() bool {
	return n == (Total{}) || n.Count > 0 && n.Count <= n.Bytes && n.Bytes <= 1<<50
}
func (n Total) includes(m Total) bool { return n.minus(m).valid() }

// Report contains only aggregate values. Moved and Restored are events in
// this pass. All other totals describe the resulting snapshot on success.
type Report struct {
	Version           int       `json:"version"`
	AsOf              time.Time `json:"as_of"`
	Mode              string    `json:"mode"`
	Status            string    `json:"status"`
	GraceDays         int       `json:"grace_days"`
	QuotaBytes        int64     `json:"quota_bytes"`
	Active            Total     `json:"active"`
	Referenced        Total     `json:"referenced"`
	Unlinked          Total     `json:"unlinked"`
	Eligible          Total     `json:"eligible"`
	Quarantined       Total     `json:"quarantined"`
	Moved             Total     `json:"moved"`
	Restored          Total     `json:"restored"`
	GrowthBytesPerDay *int64    `json:"growth_bytes_per_day"`
	DaysToQuota       *int64    `json:"days_to_quota"`
}

func (r Report) Valid() bool {
	if r.Version != 1 || r.AsOf.Unix() <= 0 || r.AsOf.Location() != time.UTC ||
		(r.Mode != "apply" && r.Mode != "restore" && r.Mode != "preview" && r.Mode != "rebind") ||
		(r.Status != "ok" && r.Status != "deferred" && r.Status != "failed") ||
		!validLimits(r.GraceDays, r.QuotaBytes) {
		return false
	}
	for _, n := range []Total{r.Active, r.Referenced, r.Unlinked, r.Eligible, r.Quarantined, r.Moved, r.Restored} {
		if !n.valid() {
			return false
		}
	}
	if r.Active.Bytes > usenet.MaxCatalogQuotaBytes || r.Moved.Count > batchCount || r.Moved.Bytes > batchBytes ||
		r.Restored.Count > 1 || r.Mode != "restore" && r.Restored.Count != 0 || r.Mode != "apply" && r.Moved.Count != 0 ||
		r.Active != r.Referenced.plus(r.Unlinked) || !r.Unlinked.includes(r.Eligible) ||
		!r.Quarantined.includes(r.Moved) || !r.Active.includes(r.Restored) {
		return false
	}
	heldOnly := r.Mode == "rebind" && r.Quarantined.Count > 0
	if r.Status == "ok" && (r.Referenced.Count == 0 && !heldOnly || r.Mode == "restore" && r.Restored.Count != 1) {
		return false
	}
	if r.Mode == "rebind" && (r.Eligible.Count != 0 || r.GrowthBytesPerDay != nil) {
		return false
	}
	if r.GrowthBytesPerDay == nil {
		return r.DaysToQuota == nil
	}
	rate := *r.GrowthBytesPerDay
	if rate < -2*usenet.MaxCatalogQuotaBytes || rate > 2*usenet.MaxCatalogQuotaBytes {
		return false
	}
	if rate <= 0 {
		return r.DaysToQuota == nil
	}
	return r.DaysToQuota != nil && *r.DaysToQuota == r.eta(rate)
}

func (r Report) eta(rate int64) int64 {
	return (max(0, r.QuotaBytes-r.Active.Bytes) + rate - 1) / rate
}

type sample struct {
	At    int64
	Bytes int64
}

// Keep one sample per UTC day for at most a week. Estimate net active
// growth only after at least 23 hours, including shorter DST days.
func (r *Report) trend(history []sample) []sample {
	now := r.AsOf.Unix()
	const day = 86400
	recent := make([]sample, 0, 8)
	for _, s := range history {
		if now-s.At <= 7*day {
			recent = append(recent, s)
		}
	}
	if len(recent) > 0 && now-recent[0].At >= 23*3600 {
		rate := (r.Active.Bytes - recent[0].Bytes) * day / (now - recent[0].At)
		r.GrowthBytesPerDay = &rate
		if rate > 0 {
			eta := r.eta(rate)
			r.DaysToQuota = &eta
		}
	}
	if len(recent) > 0 && recent[len(recent)-1].At/day == now/day {
		return recent
	}
	return append(recent, sample{now, r.Active.Bytes})
}

// A failed directory sync can leave the renamed report visible. Replace it
// once so readers see failure and the next pass discards unconfirmed age.
func publishReport(state *os.File, r Report) error {
	if err := writeJSON(state, reportFile, r); err != nil {
		r.Status = "failed"
		return errors.Join(err, writeJSON(state, reportFile, r))
	}
	return nil
}

// ReadReport accepts only the private, bounded snapshot written by this
// tool. The daemon never needs to open the ledger or any held manifests.
func ReadReport(catalog string) *Report {
	d, err := openDirectory(nil, catalog)
	if err != nil {
		return nil
	}
	defer func() { _ = d.Close() }()
	if !privateDir(d, os.Geteuid()) {
		return nil
	}
	state, err := openDirectory(d, stateDir)
	if err != nil {
		return nil
	}
	defer func() { _ = state.Close() }()
	if !privateDir(state, os.Geteuid()) {
		return nil
	}
	var r Report
	if readJSON(state, reportFile, 4096, &r) != nil || !r.Valid() || r.Mode == "preview" {
		return nil
	}
	return &r
}
