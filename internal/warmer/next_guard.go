package warmer

import "sync/atomic"

// NextTicket allows one speculative request to be withdrawn until its first
// dispatch. A pressure pause before that point remains interruptible. Once
// dispatched, even a paused fill is protected from viewer withdrawals.
type NextTicket struct {
	state atomic.Uint32
	done  chan struct{}
}

const (
	nextWaiting = iota
	nextDispatched
	nextWithdrawn
)

func NewNextTicket() *NextTicket { return &NextTicket{done: make(chan struct{})} }

// Withdraw reports whether this call won the race with dispatch.
func (t *NextTicket) Withdraw() bool {
	if !t.state.CompareAndSwap(nextWaiting, nextWithdrawn) {
		return false
	}
	close(t.done)
	return true
}

func (t *NextTicket) Withdrawn() bool { return t != nil && t.state.Load() == nextWithdrawn }

func (t *NextTicket) dispatch() bool {
	return t == nil || t.state.CompareAndSwap(nextWaiting, nextDispatched) || t.state.Load() == nextDispatched
}
