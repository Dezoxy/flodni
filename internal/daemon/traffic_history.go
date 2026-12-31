package daemon

import (
	"math/bits"
	"sync"
	"time"
)

const (
	trafficSampleInterval = 2 * time.Second
	trafficStaleAfter     = 3 * trafficSampleInterval
	trafficDetailWindow   = 5 * time.Minute
	trafficRetention      = time.Hour
	trafficHistoryLimit   = 256
	// Normal cadence needs 150 detailed rows and 55 minute rows. Allow
	// extra slots for tick jitter and for gaps splitting a minute.
	trafficDetailLimit = 180
)

// trafficCounters is one observation of cumulative process bytes. RAM,
// Disk and Fetch are the known answering paths for torrent delivery only.
type trafficCounters struct {
	Torrent, Usenet                 uint64
	TorrentDelivery, UsenetDelivery uint64
	RAM, Disk, Fetch                uint64
	routes                          routeCounters
}

type routeCounters struct {
	unknown, ramFill, ramEvicted, diskWrite             uint64
	demand, verified, unobserved, readAhead             uint64
	usenetRAM, usenetDisk, usenetNetwork, usenetUnknown uint64
}

// All rates are bytes per second. Each history row holds end age, duration
// (both milliseconds), torrent, Usenet, combined delivery, RAM and disk.
type dashboardTraffic struct {
	AgeMS              int64      `json:"age_ms"`
	IntervalMS         int64      `json:"interval_ms"`
	TorrentBps         int64      `json:"torrent_bps"`
	UsenetBps          int64      `json:"usenet_bps"`
	DeliveryBps        int64      `json:"delivery_bps"`
	TorrentDeliveryBps int64      `json:"torrent_delivery_bps"`
	UsenetDeliveryBps  int64      `json:"usenet_delivery_bps"`
	RAMBps             int64      `json:"ram_bps"`
	DiskBps            int64      `json:"disk_bps"`
	FetchBps           int64      `json:"fetch_bps"`
	History            [][7]int64 `json:"history"`

	// Aligned with History. A null records lost attribution in an older
	// interval. Omit the extension if the latest interval is unavailable.
	RouteHistory []*[17]int64         `json:"route_history,omitempty"`
	DiskRoutes   *dashboardDiskRoutes `json:"disk_routes,omitempty"`
}

// DiskRoutes covers only the latest interval. DiskBps combines the read
// deltas before rounding, so it can exceed the sum of these rates by one.
type dashboardDiskRoutes struct {
	WarmupBps       int64 `json:"warmup_bps"`
	RollingBps      int64 `json:"rolling_bps"`
	RollingWriteBps int64 `json:"rolling_write_bps"`
}

type trafficObservation struct {
	at       time.Time
	counters trafficCounters
}

type trafficWindow struct {
	from, to trafficObservation
	routeGap bool // a reset inside an archived window can be invisible at the endpoints
}

// trafficRate floors the actual interval's rate within the dashboard's
// exact integer range, even when the ticker runs late.
func trafficRate(delta uint64, elapsed time.Duration) (int64, bool) {
	hi, lo := bits.Mul64(delta, uint64(time.Second))
	if elapsed <= 0 || hi >= uint64(elapsed) {
		return 0, false
	}
	perSecond, _ := bits.Div64(hi, lo, uint64(elapsed))
	if perSecond > 1<<53-1 {
		return 0, false
	}
	return int64(perSecond), true
}

func (w trafficWindow) rates() (dashboardTraffic, *[17]int64, bool) {
	elapsed := w.to.at.Sub(w.from.at)
	valid := true
	rate := func(before, after uint64) int64 {
		if after < before {
			valid = false
			return 0
		}
		r, ok := trafficRate(after-before, elapsed)
		valid = valid && ok
		return r
	}
	a, b := w.from.counters, w.to.counters
	out := dashboardTraffic{
		IntervalMS:         elapsed.Milliseconds(),
		TorrentBps:         rate(a.Torrent, b.Torrent),
		UsenetBps:          rate(a.Usenet, b.Usenet),
		TorrentDeliveryBps: rate(a.TorrentDelivery, b.TorrentDelivery),
		UsenetDeliveryBps:  rate(a.UsenetDelivery, b.UsenetDelivery),
		RAMBps:             rate(a.RAM, b.RAM),
		DiskBps:            rate(a.Disk, b.Disk),
		FetchBps:           rate(a.Fetch, b.Fetch),
	}
	// Combine byte deltas before rounding. Cumulative totals can overflow
	// even when both individual deltas are tiny.
	total, carry := bits.Add64(b.TorrentDelivery-a.TorrentDelivery, b.UsenetDelivery-a.UsenetDelivery, 0)
	out.DeliveryBps = rate(0, total)
	if !valid || carry != 0 {
		return out, nil, false
	}
	if w.routeGap {
		return out, nil, true
	}

	// A route-only reset must not interrupt the original history. Validate
	// the component deltas before their rates are rounded independently.
	p, q := a.routes, b.routes
	route := &[17]int64{
		0, out.IntervalMS, out.TorrentDeliveryBps, out.UsenetDeliveryBps, out.FetchBps,
		rate(p.unknown, q.unknown), rate(p.ramFill, q.ramFill), rate(p.ramEvicted, q.ramEvicted),
		rate(p.diskWrite, q.diskWrite), rate(p.demand, q.demand), rate(p.verified, q.verified),
		rate(p.unobserved, q.unobserved), rate(p.readAhead, q.readAhead), rate(p.usenetRAM, q.usenetRAM),
		rate(p.usenetDisk, q.usenetDisk), rate(p.usenetNetwork, q.usenetNetwork), rate(p.usenetUnknown, q.usenetUnknown),
	}
	if !valid {
		return out, nil, true
	}
	// The rate bound and maximum 66-second window keep these sums in range.
	torrent := (b.RAM - a.RAM) + (b.Disk - a.Disk) + (b.Fetch - a.Fetch) + (q.unknown - p.unknown)
	usenet := (q.usenetRAM - p.usenetRAM) + (q.usenetDisk - p.usenetDisk) +
		(q.usenetNetwork - p.usenetNetwork) + (q.usenetUnknown - p.usenetUnknown)
	if torrent != b.TorrentDelivery-a.TorrentDelivery || usenet != b.UsenetDelivery-a.UsenetDelivery ||
		q.demand-p.demand < (q.verified-p.verified)+(q.unobserved-p.unobserved) {
		return out, nil, true
	}
	return out, route, true
}

type trafficRing struct {
	rows     []trafficWindow
	first, n int
}

func (r *trafficRing) at(i int) *trafficWindow {
	return &r.rows[(r.first+i)%len(r.rows)]
}

func (r *trafficRing) dropFirst() {
	r.rows[r.first] = trafficWindow{}
	r.first = (r.first + 1) % len(r.rows)
	r.n--
}

func (r *trafficRing) add(w trafficWindow) {
	if r.n == len(r.rows) {
		r.dropFirst()
	}
	*r.at(r.n) = w
	r.n++
}

// A zero-value trafficHistory is ready for one sampler and any number of
// dashboard readers. Only the sampler advances either ring.
type trafficHistory struct {
	mu            sync.Mutex
	previous      trafficObservation
	current       bool
	detail, older trafficRing
}

func (h *trafficHistory) observe(now time.Time, counters trafficCounters) {
	h.mu.Lock()
	defer h.mu.Unlock()
	next := trafficObservation{at: now, counters: counters}
	if h.detail.rows == nil {
		h.detail.rows = make([]trafficWindow, trafficDetailLimit)
		h.older.rows = make([]trafficWindow, trafficHistoryLimit-trafficDetailLimit)
		h.previous = next
		return
	}
	elapsed := now.Sub(h.previous.at)
	if elapsed < time.Millisecond {
		return // reordered or too short to represent on the wire
	}
	w := trafficWindow{from: h.previous, to: next}
	h.previous = next
	h.current = false
	for _, ring := range []*trafficRing{&h.older, &h.detail} {
		for ring.n > 0 && now.Sub(ring.at(0).to.at) >= trafficRetention {
			ring.dropFirst()
		}
	}
	if elapsed > trafficStaleAfter {
		return
	}
	_, route, ok := w.rates()
	if !ok {
		return
	}
	w.routeGap = route == nil
	h.current = true
	for h.detail.n > 0 && (h.detail.n == len(h.detail.rows) || now.Sub(h.detail.at(0).to.at) >= trafficDetailWindow) {
		h.archive(*h.detail.at(0))
		h.detail.dropFirst()
	}
	h.detail.add(w)
}

// Merge only adjoining observations. Keeping both counter endpoints gives
// a time-weighted rate without averaging rounded values or spanning a gap.
func (h *trafficHistory) archive(w trafficWindow) {
	if h.older.n > 0 {
		last := h.older.at(h.older.n - 1)
		if last.to.at.Equal(w.from.at) && last.to.at.Sub(last.from.at) < time.Minute {
			last.to = w.to
			last.routeGap = last.routeGap || w.routeGap
			return
		}
	}
	h.older.add(w)
}

func (h *trafficHistory) snapshot(now time.Time) *dashboardTraffic {
	h.mu.Lock()
	defer h.mu.Unlock()
	age := now.Sub(h.previous.at)
	if !h.current || age < 0 || age > trafficStaleAfter {
		return nil
	}
	out, currentRoute, _ := h.detail.at(h.detail.n - 1).rates()
	out.AgeMS = age.Milliseconds()
	out.History = make([][7]int64, 0, h.older.n+h.detail.n)
	if currentRoute != nil {
		out.RouteHistory = make([]*[17]int64, 0, cap(out.History))
	}
	for _, ring := range []*trafficRing{&h.older, &h.detail} {
		for i := 0; i < ring.n; i++ {
			w := ring.at(i)
			age := now.Sub(w.to.at)
			if age >= trafficRetention {
				continue
			}
			r, route, ok := w.rates()
			if ok {
				if out.RouteHistory != nil {
					if route != nil {
						route[0] = age.Milliseconds()
					}
					out.RouteHistory = append(out.RouteHistory, route)
				}
				out.History = append(out.History, [7]int64{age.Milliseconds(), r.IntervalMS,
					r.TorrentBps, r.UsenetBps, r.DeliveryBps, r.RAMBps, r.DiskBps})
			}
		}
	}
	return &out
}
