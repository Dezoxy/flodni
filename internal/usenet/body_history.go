package usenet

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/javi11/nntppool/v5"
)

// BodySummary contains no request data. The verified age can outlive the
// 64-completion window. A nil age means there has been no such observation.
type BodySummary struct {
	Samples            int    `json:"samples"`
	Verified           int    `json:"verified"`
	Missing            int    `json:"missing"`
	Timeout            int    `json:"timeout"`
	Canceled           int    `json:"canceled"`
	Invalid            int    `json:"invalid"`
	Unconfirmed        int    `json:"unconfirmed"`
	Latest             string `json:"latest"`
	AgeSeconds         *int64 `json:"age_seconds"`
	VerifiedAgeSeconds *int64 `json:"verified_age_seconds"`
}

// BodyEvidence reads the configured provider only. The library's source
// is immutable. A custom source cannot attest to the provider's transfers.
func (l *Library) BodyEvidence() *BodySummary {
	p, ok := l.source.(*Provider)
	if !ok || p == nil {
		return nil
	}
	s := p.bodies.snapshot()
	return &s
}

type bodyOutcome uint8

const (
	bodyVerified bodyOutcome = iota + 1
	bodyMissing
	bodyTimeout
	bodyCanceled
	bodyInvalid
	bodyUnconfirmed
)

// A deadline may expire before the request reaches the wire. These are
// transfer outcomes, never an attribution of fault to the remote service.
func bodyFailure(err error) bodyOutcome {
	if _, ok := errors.AsType[*nntppool.AttemptTimeoutError](err); ok {
		return bodyTimeout
	}
	if errors.Is(err, context.Canceled) {
		return bodyCanceled
	}
	if cause, ok := errors.AsType[net.Error](err); ok && cause.Timeout() {
		return bodyTimeout
	}
	if errors.Is(err, nntppool.ErrCRCMismatch) {
		return bodyInvalid
	}
	return bodyUnconfirmed
}

type bodyHistory struct {
	mu               sync.Mutex
	rows             [64]bodyOutcome
	next             int
	latest, verified time.Time
}

// Called after the fetch, outside the traffic and provider locks.
func (h *bodyHistory) note(outcome bodyOutcome) {
	h.mu.Lock()
	h.latest = time.Now()
	if outcome == bodyVerified {
		h.verified = h.latest
	}
	h.rows[h.next] = outcome
	h.next = (h.next + 1) % len(h.rows)
	h.mu.Unlock()
}

func (h *bodyHistory) snapshot() BodySummary {
	h.mu.Lock()
	rows, next, latest, verified := h.rows, h.next, h.latest, h.verified
	h.mu.Unlock()
	now := time.Now()
	age := func(at time.Time) *int64 {
		if at.IsZero() {
			return nil
		}
		n := int64(now.Sub(at) / time.Second)
		return &n
	}
	names := [...]string{"none", "verified", "missing", "timeout", "canceled", "invalid", "unconfirmed"}
	var counts [len(names)]int
	for _, row := range rows {
		counts[row]++
	}
	return BodySummary{
		Samples: len(rows) - counts[0], Verified: counts[bodyVerified], Missing: counts[bodyMissing],
		Timeout: counts[bodyTimeout], Canceled: counts[bodyCanceled], Invalid: counts[bodyInvalid],
		Unconfirmed: counts[bodyUnconfirmed], Latest: names[rows[(next+len(rows)-1)%len(rows)]],
		AgeSeconds: age(latest), VerifiedAgeSeconds: age(verified),
	}
}
