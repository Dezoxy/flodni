package usenet

import "time"

// AdmissionTimeout bounds NZB validation and article availability checks
// in both the daemon and the standalone probe.
const AdmissionTimeout = 5 * time.Minute
