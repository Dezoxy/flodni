package daemon

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"sync"
	"time"

	"flodni/internal/library"
	"flodni/internal/mkvfilter"
	"flodni/internal/warmup"
)

const (
	subtitlePassDry    = "dry-run"
	subtitlePassLocal  = "verified-local"
	subtitlePassPeers  = "bounded-fetch"
	subtitlePassVerify = "verify"

	subtitlePassIdle      = "idle"
	subtitlePassRunning   = "running"
	subtitlePassPaused    = "paused"
	subtitlePassComplete  = "completed"
	subtitlePassStopped   = "stopped"
	subtitlePassFailed    = "failed"
	subtitlePassScanLimit = 90 * time.Second
)

var (
	errSubtitlePassUnavailable = errors.New("subtitle maintenance unavailable")
	errSubtitlePassConflict    = errors.New("subtitle maintenance state changed or action conflicts with the active pass")
	errSubtitlePassInvalid     = errors.New("invalid subtitle maintenance request")
)

type subtitlePassRequest struct {
	Action, ID string
	PerKind    int
	Priority   [][32]byte
	Budget     int64
}

type subtitlePassKindStatus struct {
	Total    int            `json:"total"`
	Checked  int            `json:"checked"`
	Ready    int            `json:"ready"`
	Tries    int            `json:"tries"`
	Outcomes map[string]int `json:"outcomes"`
}

type subtitlePassStatus struct {
	ID          string                            `json:"id,omitempty"`
	Phase       string                            `json:"phase,omitempty"`
	State       string                            `json:"state"`
	Reason      string                            `json:"reason,omitempty"`
	Census      subtitlePassCensus                `json:"census"`
	PerKind     int                               `json:"per_kind"`
	Total       int                               `json:"total"`
	Cursor      int                               `json:"cursor"`
	Sweep       int                               `json:"sweep"`
	Checked     int                               `json:"checked"`
	Ready       int                               `json:"ready"`
	Tries       int                               `json:"tries"`
	ByKind      map[string]subtitlePassKindStatus `json:"by_kind"`
	Limit       int64                             `json:"limit"`
	Charged     int64                             `json:"charged"`
	Observed    int64                             `json:"observed"`
	Spent       int64                             `json:"spent"`
	Unknown     int64                             `json:"unknown"`
	InFlight    bool                              `json:"in_flight"`
	LocalDone   bool                              `json:"local_done"`
	Scheduling  subtitlePassSchedulingStatus      `json:"scheduling"`
	auditLosses int64
}

type subtitlePassDeps struct {
	inventory      func(context.Context, string, int, [][32]byte, func() error) ([]subtitlePassItem, subtitlePassCensus, error)
	matches        func(string, string, string, int, int64) bool
	lookup         func(context.Context, subtitleFileKey) (*mkvfilter.Projection, bool, error)
	local          func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache) (*mkvfilter.Projection, error)
	peers          func(context.Context, subtitleFileKey, *warmup.DiskWarmupCache, subtitlePeerPassControls) (*mkvfilter.Projection, subtitlePeerAttempt, error)
	persist        func(context.Context, subtitleFileKey, *mkvfilter.Projection, func(context.Context) error) error
	policy         func(string) context.Context
	current        func() bool
	busy           func() bool
	warmBusy       func() bool
	steady         func() bool
	steadyBusy     func() bool
	steadyWarmBusy func() bool
	sourceInUse    func(string) bool
	storageReady   func() bool
	live           func(string) bool
}

// subtitlePass has a single worker. The lock protects command transitions and
// a small public summary. Inventory, storage and reader work run outside it.
type subtitlePass struct {
	mu          sync.Mutex
	mount       *subtitleMount
	source      string
	store       *subtitlePassStore
	socket      *subtitlePassSocket // installed before the pass is published
	deps        subtitlePassDeps
	schedule    *subtitlePassSchedule
	head        subtitlePassHead
	rows        []subtitlePassRow
	items       map[[32]byte]subtitlePassItem
	checked     []bool
	auditLosses int64
	counts      map[string]subtitlePassKindStatus
	active      *subtitlePassJob
	failure     string // failed to publish a new snapshot or checkpoint
	closed      bool
	closeOnce   sync.Once
	closeErr    error
}

type subtitlePassJob struct {
	request    subtitlePassRequest
	head       subtitlePassHead
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	started    bool // protected by subtitlePass.mu
	finalizing bool // protected by subtitlePass.mu
	halt       int  // protected by subtitlePass.mu
}

const (
	subtitlePassPauseRequested = iota + 1
	subtitlePassStopRequested
)

func newSubtitlePass(mount *subtitleMount, source, dir string) (*subtitlePass, error) {
	if mount == nil || mount.disk == nil || source == "" || dir == "" {
		return nil, errSubtitlePassUnavailable
	}
	p, err := openSubtitlePass(mount, source, dir, subtitlePassDeps{
		inventory: inventorySubtitlePass,
		matches:   library.MatchesSubtitleStub,
		lookup:    mount.disk.lookupStored,
		local:     prepareSubtitleLocally,
		peers:     prepareSubtitleWithPeers,
		persist:   mount.disk.persistVerifiedIf,
		policy:    backgroundWarmContext,
		current: func() bool {
			return app != nil && app.subtitlePlanMount.Load() == mount
		},
		busy: func() bool {
			return playbackOpen() || hasForegroundSubtitleAttempt(mount) || subtitlePassReadInFlight()
		},
		warmBusy:       func() bool { return !addWarmer.Idle() || addWarmer.NextBusy() },
		steady:         subtitlePassSteadyPlayback,
		steadyBusy:     func() bool { return hasForegroundSubtitleAttempt(mount) },
		steadyWarmBusy: func() bool { return addWarmer.Filling() },
		sourceInUse:    subtitlePassSourceInUse,
		storageReady:   subtitlePassStorageReady,
		live:           torrentLive,
	})
	if err != nil {
		return nil, err
	}
	p.schedule = newSubtitlePassSchedule()
	p.schedule.viewerOwns = subtitlePassViewerOwnsSource
	activeSubtitlePassSchedule.Store(p.schedule)
	return p, nil
}

func openSubtitlePass(mount *subtitleMount, source, dir string, deps subtitlePassDeps) (*subtitlePass, error) {
	store, err := openSubtitlePassStore(dir)
	if err != nil {
		return nil, err
	}
	head, rows, err := store.load(mount.ctx)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	if head.Charged > head.Limit || head.Charged > head.Spent || head.Observed > head.Spent ||
		head.InFlight && (head.Phase != subtitlePassPeers || head.Charged == 0) {
		_ = store.Close()
		return nil, errSubtitlePassCheckpoint
	}
	if head.InFlight || head.State == subtitlePassRunning {
		head.State, head.Reason = subtitlePassPaused, "restart_recovery"
		if head.InFlight {
			head.InFlight = false
			head.Unknown = subtitlePassAdd(head.Unknown, 1)
			head.Reason = "metering_unknown"
		}
		if err := store.save(head.ID, head, -1, subtitlePassRow{}); err != nil {
			_ = store.Close()
			return nil, err
		}
	}
	p := &subtitlePass{mount: mount, source: source, store: store, deps: deps, head: head, rows: rows}
	p.resetCounts()
	return p, nil
}

func (p *subtitlePass) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		job := p.active
		if job != nil && !job.finalizing {
			job.cancel()
		}
		p.mu.Unlock()
		var socketErr error
		if p.socket != nil {
			socketErr = p.socket.Close()
		}
		if job != nil {
			<-job.done
		}
		if p.schedule != nil {
			activeSubtitlePassSchedule.CompareAndSwap(p.schedule, nil)
		}
		p.closeErr = errors.Join(socketErr, p.store.Close())
	})
	return p.closeErr
}

func (p *subtitlePass) status() subtitlePassStatus {
	if p == nil {
		return subtitlePassStatus{State: subtitlePassIdle}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.statusLocked(false)
}

func (p *subtitlePass) statusLocked(owner bool) subtitlePassStatus {
	head := p.head
	counts := p.counts
	if p.active != nil && !p.active.started {
		if p.active.head.ID != head.ID {
			// During a new inventory the prior snapshot stays on disk.
			counts = nil
		}
		head = p.active.head
	}
	result := subtitlePassStatus{
		Phase: head.Phase, State: head.State, Reason: head.Reason, Census: head.Census,
		PerKind: head.PerKind, Cursor: head.Cursor, Sweep: head.Sweep, Limit: head.Limit, Charged: head.Charged,
		Observed: head.Observed, Spent: head.Spent, Unknown: head.Unknown,
		InFlight: head.InFlight, LocalDone: head.LocalDone,
		Scheduling:  p.schedule.status(),
		auditLosses: p.auditLosses,
		ByKind:      make(map[string]subtitlePassKindStatus, len(counts)),
	}
	if owner {
		result.ID = head.ID
	}
	if result.State == "" {
		result.State = subtitlePassIdle
	}
	if p.active != nil {
		result.State = subtitlePassRunning
		switch p.active.halt {
		case subtitlePassPauseRequested:
			result.Reason = "operator_pause"
		case subtitlePassStopRequested:
			result.Reason = "operator_stop"
		}
	}
	if p.failure != "" && p.active == nil {
		result.State, result.Reason = subtitlePassFailed, p.failure
	}
	for kind, tally := range counts {
		if p.active != nil && !p.active.started && p.active.request.Action == subtitlePassVerify {
			tally.Checked, tally.Ready = 0, 0
		}
		tally.Outcomes = maps.Clone(tally.Outcomes)
		result.ByKind[kind] = tally
		result.Total += tally.Total
		result.Ready += tally.Ready
		result.Checked += tally.Checked
		result.Tries += tally.Tries
	}
	return result
}

func (p *subtitlePass) command(req subtitlePassRequest) (subtitlePassStatus, error) {
	if p == nil {
		return subtitlePassStatus{}, errSubtitlePassUnavailable
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.Action == "status" {
		return p.statusLocked(true), nil
	}
	if p.closed || p.mount.ctx.Err() != nil {
		return p.statusLocked(true), errSubtitlePassUnavailable
	}
	if req.Budget < 0 || req.PerKind < 0 || req.PerKind > subtitlePassItemLimit/2 || len(req.Priority) > subtitlePassItemLimit ||
		req.Action != subtitlePassDry && (req.PerKind != 0 || len(req.Priority) != 0) ||
		req.Action != subtitlePassPeers && req.Budget != 0 {
		return p.statusLocked(true), errSubtitlePassInvalid
	}
	wantID := p.head.ID
	if p.active != nil {
		wantID = p.active.head.ID
	}
	if req.ID != wantID {
		return p.statusLocked(true), errSubtitlePassConflict
	}
	if job := p.active; job != nil {
		if job.finalizing || p.failure != "" {
			return p.statusLocked(true), errSubtitlePassConflict
		}
		switch req.Action {
		case "pause":
			// A new inventory cannot be resumed until its snapshot commits.
			if job.request.Action == subtitlePassDry && !job.started || job.halt == subtitlePassStopRequested {
				return p.statusLocked(true), errSubtitlePassConflict
			}
			job.halt = subtitlePassPauseRequested
		case "stop":
			job.halt = subtitlePassStopRequested
		default:
			return p.statusLocked(true), errSubtitlePassConflict
		}
		job.cancel()
		return p.statusLocked(true), nil
	}

	next := p.head
	switch req.Action {
	case subtitlePassDry:
		if p.head.ID != "" && p.head.State != subtitlePassComplete && p.head.State != subtitlePassStopped {
			return p.statusLocked(true), errSubtitlePassConflict
		}
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return p.statusLocked(true), err
		}
		next = subtitlePassHead{ID: hex.EncodeToString(b[:]), Phase: subtitlePassDry, PerKind: req.PerKind}
		req.Priority = append([][32]byte(nil), req.Priority...)
	case "resume":
		if next.State != subtitlePassPaused || p.failure != "" {
			return p.statusLocked(true), errSubtitlePassConflict
		}
		if next.Phase == subtitlePassVerify &&
			p.counts["movies"].Checked+p.counts["tv"].Checked < next.Cursor {
			// A restarted process has no fresh evidence for the audited
			// prefix. Verify is local and can safely replay it.
			next.Cursor = 0
		}
	case "stop":
		if next.ID == "" || next.State != subtitlePassPaused && p.failure == "" {
			return p.statusLocked(true), errSubtitlePassConflict
		}
	case subtitlePassLocal, subtitlePassPeers, subtitlePassVerify:
		if next.ID == "" || next.State != subtitlePassComplete && next.State != subtitlePassStopped || p.failure != "" {
			return p.statusLocked(true), errSubtitlePassConflict
		}
		switch req.Action {
		case subtitlePassLocal:
			if next.LocalDone {
				return p.statusLocked(true), errSubtitlePassConflict
			}
		case subtitlePassPeers:
			if req.Budget == 0 || !next.LocalDone || next.Limit != 0 {
				return p.statusLocked(true), errSubtitlePassConflict
			}
			next.Limit = req.Budget
		}
		next.Cursor, next.Sweep, next.Phase = 0, 0, req.Action
	default:
		return p.statusLocked(true), errSubtitlePassInvalid
	}
	next.State, next.Reason = subtitlePassRunning, ""
	ctx, cancel := context.WithCancel(p.mount.ctx)
	job := &subtitlePassJob{request: req, head: next, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	p.active = job
	p.failure = ""
	go p.run(job)
	return p.statusLocked(true), nil
}

func (p *subtitlePass) resetCounts() {
	p.checked = make([]bool, len(p.rows))
	p.counts = map[string]subtitlePassKindStatus{
		"movies": {Outcomes: make(map[string]int)},
		"tv":     {Outcomes: make(map[string]int)},
	}
	for _, row := range p.rows {
		p.addCounts(row, false, 1)
	}
}

// addCounts is called under p.mu, or during construction before publication.
func (p *subtitlePass) addCounts(row subtitlePassRow, checked bool, delta int) {
	tally := p.counts[row.Kind]
	tally.Total += delta
	tally.Tries += delta * row.Tries
	if checked {
		tally.Checked += delta
		if row.Ready {
			tally.Ready += delta
		}
	}
	tally.Outcomes[row.Outcome] += delta
	p.counts[row.Kind] = tally
}

func (p *subtitlePass) checkpoint(head subtitlePassHead, index int, row subtitlePassRow, checked bool) error {
	if err := p.store.save(head.ID, head, index, row); err != nil {
		p.mu.Lock()
		p.failure = "checkpoint_error"
		p.mu.Unlock()
		return errSubtitlePassCheckpoint
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.head = head
	if p.active != nil && !p.active.started {
		if p.active.request.Action == subtitlePassVerify {
			p.resetCounts()
		}
		p.active.started = true
	}
	if index >= 0 {
		if checked && head.Phase == subtitlePassVerify && p.rows[index].Ready && !row.Ready {
			p.auditLosses = subtitlePassAdd(p.auditLosses, 1)
		}
		p.addCounts(p.rows[index], p.checked[index], -1)
		p.rows[index], p.checked[index] = row, checked
		p.addCounts(row, checked, 1)
	}
	return nil
}
