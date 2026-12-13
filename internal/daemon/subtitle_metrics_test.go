package daemon

import (
	"context"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fuse"

	"flodni/internal/promtext"
)

func TestVirtualMKVFirstReadMetrics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		verdict   virtualMKVReadOutcome
		wantErrno syscall.Errno
	}{
		{"served", virtualMKVServed, 0},
		{"raw_error", virtualMKVRawError, syscall.EIO},
		{"raw_timeout", virtualMKVRawTimeout, syscall.ETIMEDOUT},
		{"subtitle_read_timeout", virtualMKVSubtitleTimeout, syscall.ETIMEDOUT},
		{"subtitle_range_timeout", virtualMKVSubtitleTimeout, syscall.EIO},
		{"subtitle_error", virtualMKVSubtitleError, syscall.EIO},
		{"canceled", virtualMKVCanceled, syscall.EINTR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := useEngineReadPath(t)
			data, _ := subtitleViewFixture(t)
			h := engineHandle("/test/subtitle-read-metrics.mkv", int64(len(data)))
			h.subtitleView = new(subtitleView)
			var cause error
			if tc.wantErrno == syscall.ETIMEDOUT {
				cause = errFuseReadTimeout
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			ready := make([]byte, len(data))
			replaceRead := func(_ *MkvHandle, _ context.Context, dest []byte, _ int64) (fuse.ReadResult, syscall.Errno) {
				switch tc.verdict {
				case virtualMKVRawError:
					return nil, syscall.EIO
				case virtualMKVRawTimeout, virtualMKVCanceled:
					cancel(cause)
					return nil, syscall.EINTR
				}
				copy(dest, data)
				return fuse.ReadResultData(dest), 0
			}
			prev := readInnerCall
			readInnerCall = replaceRead
			t.Cleanup(func() { readInnerCall = prev })
			useVerifiedSubtitleMetadata(t, engine, data)
			if tc.verdict == virtualMKVSubtitleTimeout || tc.verdict == virtualMKVSubtitleError {
				engine.blockContextFn = func(ctx context.Context, _ string, _ int, off int64, p []byte) (int, error) {
					if tc.verdict == virtualMKVSubtitleTimeout {
						if tc.wantErrno == syscall.EIO {
							return 0, errSubtitleRangeTimeout
						}
						// Final FUSE verdict changes to ETIMEDOUT even when the
						// context is canceled after the raw read succeeds.
						cancel(cause)
						return 0, ctx.Err()
					}
					// A valid EBML marker followed by an invalid element header.
					if off == 0 && len(p) == 4 {
						return copy(p, data), nil
					}
					clear(p)
					return len(p), nil
				}
			}
			before := subtitleMetrics.firstRead[tc.verdict].Count()
			timeoutBefore := subtitleMetrics.prepare[subtitlePrepareTimeout].Count()
			formatBefore := subtitleMetrics.prepare[subtitlePrepareFormatError].Count()
			if _, got := h.Read(ctx, ready, 0); got != tc.wantErrno {
				t.Fatalf("read returned %v, want %v", got, tc.wantErrno)
			}
			if tc.verdict == virtualMKVSubtitleTimeout && subtitleMetrics.prepare[subtitlePrepareTimeout].Count() != timeoutBefore+1 {
				t.Error("did not record the preparation timeout")
			}
			if tc.verdict == virtualMKVSubtitleError && subtitleMetrics.prepare[subtitlePrepareFormatError].Count() != formatBefore+1 {
				t.Error("did not record the parser error")
			}
			if _, got := h.Read(ctx, ready, 0); tc.wantErrno == 0 && got != 0 {
				t.Fatalf("repeat read returned %v", got)
			}
			if got := subtitleMetrics.firstRead[tc.verdict].Count() - before; got != 1 {
				t.Fatalf("recorded %d %q first reads, want 1", got, tc.name)
			}
		})
	}
}

func TestSubtitlePreparationMetricsOutcomes(t *testing.T) {
	ctx, cancel := context.WithTimeoutCause(t.Context(), 0, errFuseReadTimeout)
	defer cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want subtitlePrepareOutcome
	}{
		{"ready", t.Context(), nil, subtitlePrepareReady},
		{"read deadline", ctx, context.Canceled, subtitlePrepareTimeout},
		{"range deadline", t.Context(), errSubtitleRangeTimeout, subtitlePrepareTimeout},
		{"reader budget", t.Context(), errSubtitleBudgetRefused, subtitlePrepareBudgetRefused},
		{"canceled", t.Context(), context.Canceled, subtitlePrepareCanceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifySubtitlePreparation(tc.ctx, tc.err); got != tc.want {
				t.Errorf("classified as %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSubtitleMetricExposition(t *testing.T) {
	var stats subtitleStats
	stats.firstRead[virtualMKVSubtitleTimeout].Add(8 * time.Second)
	stats.prepare[subtitlePrepareFormatError].Add(time.Millisecond)
	stats.cache[subtitleMemory][subtitleCacheMiss].Add(1)
	stats.cache[subtitleDisk][subtitleCacheHit].Add(1)
	stats.writeFailures[subtitleWriteIO].Add(1)
	stats.retries.Add(1)
	stats.verifiedBytes.Add(161)
	var w promtext.Writer
	stats.collect(&w)
	if err := w.Err(); err != nil {
		t.Fatal(err)
	}
	if err := promtext.Lint(w.Bytes()); err != nil {
		t.Fatal(err)
	}
	body := string(w.Bytes())
	for _, want := range []string{
		`flodni_virtual_mkv_first_read_seconds_count{outcome="subtitle_timeout"} 1`,
		`flodni_virtual_mkv_first_read_seconds_sum{outcome="subtitle_timeout"} 8`,
		`flodni_subtitle_prepare_seconds_count{outcome="format_error"} 1`,
		`flodni_subtitle_plan_cache_lookups_total{layer="memory",outcome="miss"} 1`,
		`flodni_subtitle_plan_cache_lookups_total{layer="disk",outcome="hit"} 1`,
		`flodni_subtitle_plan_cache_write_failures_total{reason="io_error"} 1`,
		`flodni_subtitle_prepare_retries_total 1`,
		`flodni_subtitle_verified_fetch_bytes_total 161`,
	} {
		if !strings.Contains(body, want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
}
