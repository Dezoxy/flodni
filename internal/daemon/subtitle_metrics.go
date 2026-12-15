package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/mkvfilter"
	"flodni/internal/promtext"
)

type virtualMKVReadOutcome int

const (
	virtualMKVServed virtualMKVReadOutcome = iota
	virtualMKVCanceled
	virtualMKVRawTimeout
	virtualMKVRawError
	virtualMKVSubtitleTimeout
	virtualMKVSubtitleError
	virtualMKVReadOutcomes
)

var virtualMKVReadLabels = [virtualMKVReadOutcomes]string{
	"served", "canceled", "raw_timeout", "raw_error", "subtitle_timeout", "subtitle_error",
}

type subtitlePrepareOutcome int

const (
	subtitlePrepareReady subtitlePrepareOutcome = iota
	subtitlePrepareTimeout
	subtitlePrepareCanceled
	subtitlePrepareFormatError
	subtitlePrepareBudgetRefused
	subtitlePrepareSourceError
	subtitlePrepareOutcomes
)

var subtitlePrepareLabels = [subtitlePrepareOutcomes]string{
	"ready", "timeout", "canceled", "format_error", "budget_refused", "source_error",
}

const (
	subtitleMemory = iota
	subtitleDisk
	subtitleCacheLayers
)

const (
	subtitleCacheHit = iota
	subtitleCacheMiss
	subtitleCacheOutcomes
)

const (
	subtitleWriteQueueFull = iota
	subtitleWriteUnsupported
	subtitleWriteIO
	subtitleWriteQuotaFull
	subtitleWriteReasons
)

// All observations have bounded labels. A scrape does not need the torrent,
// handle or cache locks.
type subtitleStats struct {
	firstRead     [virtualMKVReadOutcomes]TTFFHistogram
	prepare       [subtitlePrepareOutcomes]TTFFHistogram
	cache         [subtitleCacheLayers][subtitleCacheOutcomes]atomic.Int64
	writeFailures [subtitleWriteReasons]atomic.Int64
	retries       atomic.Int64
	verifiedBytes atomic.Int64
}

var subtitleMetrics subtitleStats

func classifyVirtualMKVRead(errno syscall.Errno, served, subtitle, metadataTimeout bool) virtualMKVReadOutcome {
	switch {
	case errno == 0 && served:
		return virtualMKVServed
	case errno == syscall.EINTR:
		return virtualMKVCanceled
	case subtitle && (errno == syscall.ETIMEDOUT || metadataTimeout):
		return virtualMKVSubtitleTimeout
	case subtitle:
		return virtualMKVSubtitleError
	case errno == syscall.ETIMEDOUT:
		return virtualMKVRawTimeout
	default:
		return virtualMKVRawError
	}
}

func subtitleMetadataTimedOut(ctx context.Context, err error) bool {
	return errors.Is(err, errSubtitleRangeTimeout) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(context.Cause(ctx), errFuseReadTimeout) || errors.Is(ctx.Err(), context.DeadlineExceeded)
}

func classifySubtitlePreparation(ctx context.Context, err error) subtitlePrepareOutcome {
	switch {
	case err == nil:
		return subtitlePrepareReady
	case subtitleMetadataTimedOut(ctx, err):
		return subtitlePrepareTimeout
	case errors.Is(err, context.Canceled):
		return subtitlePrepareCanceled
	case errors.Is(err, mkvfilter.ErrFormat), errors.Is(err, mkvfilter.ErrUnsupportedMP4):
		return subtitlePrepareFormatError
	case errors.Is(err, errSubtitleBudgetRefused):
		return subtitlePrepareBudgetRefused
	default:
		return subtitlePrepareSourceError
	}
}

func (m *subtitleStats) observePreparation(start time.Time, ctx context.Context, err error) {
	m.prepare[classifySubtitlePreparation(ctx, err)].Add(time.Since(start))
}

func (m *subtitleStats) collect(w *promtext.Writer) {
	reads := make([]promtext.Histogram, 0, len(virtualMKVReadLabels))
	for i, outcome := range virtualMKVReadLabels {
		reads = append(reads, promHistogram(&m.firstRead[i], lbl("outcome", outcome)))
	}
	w.Histogram("flodni_virtual_mkv_first_read_seconds",
		"Duration of the first in-bounds nonempty FUSE read request per subtitle-view handle, including projection and failures.", reads...)

	preparations := make([]promtext.Histogram, 0, len(subtitlePrepareLabels))
	for i, outcome := range subtitlePrepareLabels {
		preparations = append(preparations, promHistogram(&m.prepare[i], lbl("outcome", outcome)))
	}
	w.Histogram("flodni_subtitle_prepare_seconds",
		"Duration of active subtitle preparation attempts, excluding cache lookup, shared wait and time paused between requests.", preparations...)

	lookups := make([]promtext.Sample, 0, subtitleCacheLayers*subtitleCacheOutcomes)
	for i, layer := range [subtitleCacheLayers]string{"memory", "disk"} {
		for j, outcome := range [subtitleCacheOutcomes]string{"hit", "miss"} {
			lookups = append(lookups, promSample(m.cache[i][j].Load(), lbl("layer", layer), lbl("outcome", outcome)))
		}
	}
	w.Counter("flodni_subtitle_plan_cache_lookups_total",
		"Subtitle plan cache lookups by layer and outcome. Includes initial attempts and resumed memory misses.", lookups...)
	w.Counter("flodni_subtitle_plan_cache_write_failures_total",
		"Subtitle plans skipped or lost on a failed disk save.",
		promSample(m.writeFailures[subtitleWriteQueueFull].Load(), lbl("reason", "queue_full")),
		promSample(m.writeFailures[subtitleWriteUnsupported].Load(), lbl("reason", "unsupported_plan")),
		promSample(m.writeFailures[subtitleWriteIO].Load(), lbl("reason", "io_error")),
		promSample(m.writeFailures[subtitleWriteQuotaFull].Load(), lbl("reason", "quota_full")))
	w.Counter("flodni_subtitle_prepare_retries_total",
		"Subtitle preparation attempts resumed from a paused parser.", promSample(m.retries.Load()))
	w.Counter("flodni_subtitle_verified_fetch_bytes_total",
		"Metadata bytes returned by verified torrent reads. Counts delivered bytes, including partial reads. This is not peer network traffic.", promSample(m.verifiedBytes.Load()))
}

func collectSubtitlePlanStorage(w *promtext.Writer) {
	collectSubtitleWarmAdd(w)
	collectSubtitlePass(w)
	var stats subtitlePlanDiskStats
	var quota int64
	if app != nil {
		if mount := app.subtitlePlanMount.Load(); mount != nil && mount.disk != nil {
			stats = mount.disk.storageStats()
			quota = mount.disk.quota
		}
	}
	ready := int64(0)
	if stats.ready {
		ready = 1
	}
	w.Gauge("flodni_subtitle_plan_cache_bytes", "Accounted bytes charged for persistent subtitle plan records and staging.", promSample(stats.bytes))
	w.Gauge("flodni_subtitle_plan_cache_quota_bytes", "Configured persistent subtitle record storage limit in bytes or zero when disabled.", promSample(quota))
	w.Gauge("flodni_subtitle_plan_cache_inventory_ready", "One after the persistent subtitle cache inventory has finished successfully, zero otherwise.", promSample(ready))
	w.Gauge("flodni_subtitle_plan_cache_records", "Stored subtitle plan record files by layout, prior to content validation.",
		promSample(stats.legacy, lbl("layout", "legacy")),
		promSample(stats.sharded, lbl("layout", "sharded")))
}
