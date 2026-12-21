package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
)

// Shared layouts use the full viewer count to name and size their single file.
func matrixLabel(id, viewers int) string {
	if viewers > 8 {
		return fmt.Sprintf("V%02d", id+1)
	}
	return string(rune('A' + id))
}

func matrixFileSize(viewers int) int64 {
	if viewers > 8 {
		return 32<<20 + 12345
	}
	return capacitySize
}

// Both helpers must agree on one canonical workload before touching fixtures.
func matrixConfig() (viewers int, layout string, mbps int, err error) {
	v := os.Getenv("CAPACITY_VIEWERS")
	viewers, err = strconv.Atoi(v)
	if err != nil || strconv.Itoa(viewers) != v || !slices.Contains([]int{1, 2, 4, 8, 16, 32}, viewers) {
		return 0, "", 0, errors.New("invalid CAPACITY_VIEWERS")
	}
	layout = os.Getenv("CAPACITY_LAYOUT")
	if layout != "separate" && (layout != "shared" || viewers == 1) {
		return 0, "", 0, errors.New("invalid CAPACITY_LAYOUT")
	}
	m := os.Getenv("CAPACITY_MBPS")
	mbps, err = strconv.Atoi(m)
	if err != nil || strconv.Itoa(mbps) != m || (mbps != 8 && mbps != 25 && mbps != 80) {
		return 0, "", 0, errors.New("invalid CAPACITY_MBPS")
	}
	return viewers, layout, mbps, nil
}

// Called only after every read has passed byte verification. A simultaneous
// launch alone does not establish that steady work overlapped for all viewers.
func checkMatrixOverlap(readers []capacityReader) error {
	start := readers[0].reads[1].start
	end := readers[0].reads[len(readers[0].reads)-1].end
	for _, r := range readers[1:] {
		if first := r.reads[1].start; first.After(start) {
			start = first
		}
		if last := r.reads[len(r.reads)-1].end; last.Before(end) {
			end = last
		}
	}
	for _, r := range readers {
		count := 0
		for _, call := range r.reads[1:] {
			if !call.start.Before(start) && !call.end.After(end) {
				count++
			}
		}
		if count < 2 {
			return errors.New("insufficient matrix overlap")
		}
	}
	return nil
}
