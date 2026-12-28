package main

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const importPath = "/api/bridge/imports"
const routeImportExpired routeResult = "expired"

var importBatch = regexp.MustCompile(`^[0-9a-f]{32}$`)

func validImportRequest(h http.Header) bool {
	pages, keys := h.Values("X-Flodni-Page"), h.Values("X-Flodni-Batch")
	if len(pages) != 1 {
		return false
	}
	if pages[0] == "0" {
		return len(keys) == 0
	}
	n, err := strconv.Atoi(pages[0])
	return err == nil && n > 0 && n < 1000 && strconv.Itoa(n) == pages[0] &&
		len(keys) == 1 && importBatch.MatchString(keys[0])
}

// Re-screen every page with the same credentials and field rules as the
// default snapshot. Only the first page carries full-journal totals.
func projectImportPage(raw []byte, h http.Header, secrets []string) ([]byte, bool) {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil, false
	}
	in := object(raw)
	version, _ := read[string](in["version"])
	schema, _ := read[int](in["schema"])
	page, ok := read[int](in["page"])
	batch, _ := read[string](in["batch"])
	if !ok || page < 0 || page >= 1000 || strconv.Itoa(page) != h.Get("X-Flodni-Page") || schema != 1 ||
		!releaseVersion.MatchString(version) || !importBatch.MatchString(batch) ||
		page > 0 && batch != h.Get("X-Flodni-Batch") {
		return nil, false
	}
	for _, secret := range secrets {
		if strings.Contains(batch, secret) {
			return nil, false
		}
	}
	total, ok := read[int64](in["total_jobs"])
	if !ok || total < 0 || total > 200_000 {
		return nil, false
	}
	left := total - int64(page)*200
	rows, valid := read[[]json.RawMessage](in["jobs"])
	if left < 0 || page > 0 && left == 0 || !valid || int64(len(rows)) != min(left, 200) {
		return nil, false
	}
	jobs, valid := projectJobs(rows, secrets)
	if !valid {
		return nil, false
	}
	out := output{"schema": 1, "version": version, "batch": batch, "page": page, "total_jobs": total, "jobs": jobs}
	if page == 0 {
		status := statusProjection(object(in["status"]), total)
		if status == nil {
			return nil, false
		}
		out["status"] = status
		projectBridgeActivity(in, out)
	}
	body, err := json.Marshal(out)
	return body, err == nil
}
