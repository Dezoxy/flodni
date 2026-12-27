package main

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"time"
)

// Only fixed outcomes enter the window. Never retain error text or requests.
type routeResult string

const (
	routeOK        routeResult = ""
	routeInvalid   routeResult = "invalid"
	routeLarge     routeResult = "too_large"
	routeUpstream  routeResult = "upstream"
	routeBusy      routeResult = "busy"
	routeTimeout   routeResult = "timeout"
	routeCanceled  routeResult = "canceled"
	routeTransport routeResult = "transport"
)

func requestFailure(err error) routeResult {
	if errors.Is(err, context.Canceled) {
		return routeCanceled
	}
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		return routeTimeout
	}
	return routeTransport
}

type routeSample struct {
	ms     int64
	result routeResult
}

const routeWindow = 64
const routeGroup = 8

type routeHealth struct {
	mu          sync.Mutex
	last        int64
	ring        [routeWindow]routeSample
	next, count int
}

func (h *routeHealth) finish(start time.Time, result routeResult) {
	now := time.Now()
	h.record(now, now.Sub(start), result)
}

func (h *routeHealth) record(now time.Time, elapsed time.Duration, result routeResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if result == routeOK {
		h.last = max(h.last, now.Unix())
	}
	h.ring[h.next] = routeSample{ms: elapsed.Milliseconds(), result: result}
	h.next = (h.next + 1) % routeWindow
	h.count = min(routeWindow, h.count+1)
}

type routeSummary struct {
	Samples int                   `json:"samples"`
	P95     *int64                `json:"p95_ms"`
	Last    *int64                `json:"last_success_unix"`
	History []map[routeResult]int `json:"history"`
}

// Copy under the lock, then group oldest first and compute nearest-rank p95
// without holding up a source handler. Only the newest group can be partial.
func (h *routeHealth) snapshot() routeSummary {
	h.mu.Lock()
	ring, n, next, last := h.ring, h.count, h.next, h.last
	h.mu.Unlock()
	row := routeSummary{Samples: n, History: make([]map[routeResult]int, 0, routeWindow/routeGroup)}
	if n == 0 {
		return row
	}
	if last != 0 {
		row.Last = &last
	}
	var times [routeWindow]int64
	for i := range n {
		sample := ring[(next+routeWindow-n+i)%routeWindow]
		times[i] = sample.ms
		if i%routeGroup == 0 {
			row.History = append(row.History, make(map[routeResult]int))
		}
		group := row.History[i/routeGroup]
		group["samples"]++
		if sample.result != routeOK {
			group[sample.result]++
		}
	}
	slices.Sort(times[:n])
	p95 := times[(95*n-1)/100]
	row.P95 = &p95
	return row
}
