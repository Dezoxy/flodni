package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

type pollSummary struct {
	Pairs           int     `json:"pairs"`
	OpenSessions    int     `json:"open_sessions"`
	GapMS           float64 `json:"gap_ms"`
	MinReads        int     `json:"min_reads"`
	DashboardBytes  int     `json:"dashboard_bytes"`
	PrometheusBytes int     `json:"prometheus_bytes"`
}

type pollEvidence struct {
	spans   [2]capacitySpan
	summary pollSummary
}

func newPollClient() *http.Client {
	return &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DisableCompression: true, DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func pollBody(ctx context.Context, client *http.Client, path string, limit int64) []byte {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:9080"+path, nil)
	if err != nil {
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if closeErr := resp.Body.Close(); err != nil || closeErr != nil || resp.StatusCode != http.StatusOK || int64(len(body)) > limit {
		return nil
	}
	return body
}

// Require each aggregate field exactly once. Decoding straight into a struct
// would silently accept a later field overwriting an earlier session count.
func pollDashboard(body []byte) bool {
	d := json.NewDecoder(bytes.NewReader(body))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') || !json.Valid(body) {
		return false
	}
	want := map[string]string{"open_sessions": "4", "sessions_visible": "false", "sessions": "[]"}
	matched := 0
	for d.More() {
		key, err := d.Token()
		var value json.RawMessage
		if err != nil || d.Decode(&value) != nil {
			return false
		}
		name := key.(string)
		if expected, ok := want[name]; ok {
			if string(value) != expected {
				return false
			}
			want[name] = ""
			matched++
		}
	}
	return matched == len(want)
}

func pollMetrics(body []byte) bool {
	found := false
	for line := range bytes.Lines(body) {
		if bytes.HasPrefix(bytes.TrimSpace(line), []byte("flodni_sessions_open")) {
			if found || string(line) != "flodni_sessions_open 4\n" {
				return false
			}
			found = true
		}
	}
	return found
}

// The viewers already run in their own goroutines. Run both pairs here
// after releasing the barrier, without adding any waits to their read loops.
func pollCore(ctx context.Context, client *http.Client) (pollEvidence, error) {
	var p pollEvidence
	for i := range p.spans {
		if i > 0 {
			select {
			case <-ctx.Done():
				return pollEvidence{}, context.Cause(ctx)
			case <-time.After(2 * time.Second):
			}
		}
		p.spans[i].start = time.Now()
		dashboard := pollBody(ctx, client, "/api/dashboard/v1", 256<<10)
		if !pollDashboard(dashboard) {
			return pollEvidence{}, errors.New("dashboard poll failed")
		}
		metrics := pollBody(ctx, client, "/metrics/prometheus", 2<<20)
		if !pollMetrics(metrics) {
			return pollEvidence{}, errors.New("prometheus poll failed")
		}
		p.spans[i].end = time.Now()
		p.summary.Pairs++
		p.summary.DashboardBytes += len(dashboard)
		p.summary.PrometheusBytes += len(metrics)
	}
	p.summary.OpenSessions = 4
	return p, nil
}

// Only called after all viewer reads have passed byte verification.
func (p pollEvidence) report(readers []capacityReader) (*pollSummary, error) {
	first, second := p.spans[0], p.spans[1]
	p.summary.GapMS = milliseconds(second.start.Sub(first.end))
	p.summary.MinReads = matrixReads
	for _, r := range readers {
		if first.start.Before(r.reads[0].end) || second.end.After(r.reads[len(r.reads)-1].end) {
			return nil, errors.New("insufficient poll overlap")
		}
		count := 0
		for _, read := range r.reads[1:] {
			if read.start.After(first.end) && read.end.Before(second.start) {
				count++
			}
		}
		p.summary.MinReads = min(p.summary.MinReads, count)
	}
	if p.summary.MinReads < 2 || p.summary.GapMS < 2000 {
		return nil, errors.New("insufficient poll overlap")
	}
	return &p.summary, nil
}
