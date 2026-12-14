package daemon

import (
	"context"
	"time"
)

// subtitlePassCensusGate belongs to one worker. The current directory, sort
// and partial inventory stay in memory during foreground scheduling waits.
type subtitlePassCensusGate struct {
	pass      *subtitlePass
	ctx       context.Context
	remaining time.Duration
	lastWork  time.Time
	nextPoll  time.Time
}

func newSubtitlePassCensusGate(p *subtitlePass, ctx context.Context) *subtitlePassCensusGate {
	return &subtitlePassCensusGate{pass: p, ctx: ctx, remaining: subtitlePassScanLimit, lastWork: time.Now()}
}

func (g *subtitlePassCensusGate) progress() error { return g.check(false) }

func (g *subtitlePassCensusGate) check(force bool) error {
	if err := g.ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	g.remaining -= now.Sub(g.lastWork)
	g.lastWork = now
	if g.remaining <= 0 {
		return context.DeadlineExceeded
	}
	s := g.pass.schedule
	if s == nil {
		return nil
	}
	// Physical open/read/seek and import events are atomic. Poll the warmer
	// and session registries less often than files are visited.
	foreground := &s.foreground
	if s.peerPhase.Load() {
		foreground = &s.urgent
	}
	if !force && now.Before(g.nextPoll) && !foreground.busy(now) && !s.importing.busy(now) {
		return nil
	}
	err := s.wait(g.ctx, 0, false, subtitlePassWaitNone, g.pass.admit)
	g.lastWork = time.Now()
	g.nextPoll = g.lastWork.Add(subtitlePassWaitPoll)
	return err
}
