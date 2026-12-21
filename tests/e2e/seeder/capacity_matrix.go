package main

import (
	"errors"
	"os"
	"strconv"
)

// Both helpers must agree on one canonical workload before touching fixtures.
func matrixConfig() (viewers int, layout string, mbps int, err error) {
	v := os.Getenv("CAPACITY_VIEWERS")
	viewers, err = strconv.Atoi(v)
	if err != nil || strconv.Itoa(viewers) != v || (viewers != 1 && viewers != 2 && viewers != 4 && viewers != 8) {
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
