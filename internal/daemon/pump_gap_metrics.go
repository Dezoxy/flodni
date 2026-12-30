package daemon

import (
	"sync/atomic"

	"flodni/internal/promtext"
)

// Attempts and publications also feed the existing engine history.
var pumpRepairAttempts, pumpRepairPublications atomic.Int64

var repairStats struct {
	unpublished, advanced, noGain, unknown, prefixBytes atomic.Int64
	pressure, demand, slots                             atomic.Int64
}

func collectPumpRepairProm(w *promtext.Writer) {
	w.Counter("flodni_pump_repair_attempts_total", "Admitted pump gap repairs, including in-flight attempts.", promSample(pumpRepairAttempts.Load()))
	w.Counter("flodni_pump_repair_publications_total", "Complete pump gap repairs accepted into RAM.", promSample(pumpRepairPublications.Load()))
	w.Counter("flodni_pump_repair_unpublished_total", "Completed pump gap attempts without RAM publication.", promSample(repairStats.unpublished.Load()))
	w.Counter("flodni_pump_repair_coverage_total", "Contiguous coverage after publication compared from the same reader position and within the same repair window. No gain includes decreases.",
		promSample(repairStats.advanced.Load(), lbl("result", "advanced")),
		promSample(repairStats.noGain.Load(), lbl("result", "no_gain")),
		promSample(repairStats.unknown.Load(), lbl("result", "unknown")))
	w.Counter("flodni_pump_repair_prefix_bytes_total", "Observed positive changes in the contiguous prefix after publication, including reconnected cached bytes.", promSample(repairStats.prefixBytes.Load()))
	w.Counter("flodni_pump_repair_deferrals_total", "Pump gap checks deferred for piece pressure, foreground work or data slot contention.",
		promSample(repairStats.pressure.Load(), lbl("reason", "pressure")),
		promSample(repairStats.demand.Load(), lbl("reason", "demand")),
		promSample(repairStats.slots.Load(), lbl("reason", "slots")))
}
