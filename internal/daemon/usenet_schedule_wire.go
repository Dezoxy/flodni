package daemon

import (
	"os"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/promtext"
	"flodni/internal/usenet"
)

func (u *usenetRuntime) startSchedule(dir string, auth *apiauth.Tokens) {
	if os.Getenv("FLODNI_USENET_SCHEDULED_RECHECKS") != "1" || auth.Mode() != apiauth.ModeScoped || u.library == nil {
		return
	}
	lib := u.library
	s := &checkSchedule{
		gate: &u.checking, now: time.Now, check: lib.RecheckScheduled, missing: usenet.ErrUnsupported,
		known: func(id string) bool { return lib.Get(id) != nil },
		busy: func() bool {
			open, _ := liveUsenetSessions(0)
			return open != 0 || piecePressure.active.Load() || usenetWarmupBusy()
		},
	}
	u.schedule = s
	s.open(dir)
	if s.ready.Load() {
		s.startWorker()
	}
}

func collectScheduleProm(w *promtext.Writer, s *checkSchedule) {
	w.Gauge("flodni_usenet_scheduled_rechecks_ready", "Whether the optional Usenet recheck scheduler has usable cooldown storage.", promSample(int64(boolToInt(s != nil && s.ready.Load()))))
	if s == nil {
		s = &checkSchedule{}
	}
	w.Counter("flodni_usenet_scheduled_rechecks_total", "Scheduled Usenet attempts by outcome, including interrupted reservations.",
		promSample(s.available.Load(), lbl("outcome", "available")),
		promSample(s.absent.Load(), lbl("outcome", "missing")),
		promSample(s.failed.Load(), lbl("outcome", "failed")),
		promSample(s.interrupted.Load(), lbl("outcome", "interrupted")))
}
