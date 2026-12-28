package main

import (
	"strings"
	"testing"
)

func TestSubmissionProjection(t *testing.T) {
	const row = `{"day":"2027-01-01","app":"radarr","protocol":"torrent","counts":{"accepted":6,"pending":0,"imported":3,"failed":2,"mixed":0,"partial":0,"unknown":1}}`
	wrap := func(rows string) string { return `"submissions":{"today":"2027-01-30","rows":[` + rows + `]}` }
	checkProjection(t, bridgeJSON, wrap(row), wrap(row))
	checkProjection(t, bridgeJSON, wrap(""), wrap(""))
	checkProjection(t, coreJSON, wrap(row), "")
	const maximum = `{"day":"2027-01-30","app":"radarr","protocol":"torrent","counts":{"accepted":9007199254740991,"pending":0,"imported":9007199254740991,"failed":0,"mixed":0,"partial":0,"unknown":0}}`
	checkProjection(t, bridgeJSON, wrap(maximum), wrap(maximum))
	checkProjection(t, bridgeJSON, wrap(strings.ReplaceAll(maximum, "9007199254740991", "9007199254740992")), "")
	for _, bad := range []string{
		row + "," + row,
		strings.Replace(row, "2027-01-01", "2026-12-31", 1),
		strings.Replace(row, "2027-01-01", "2027-01-31", 1),
		strings.Replace(row, "radarr", "private", 1),
		strings.Replace(row, `"pending":0`, `"pending":null`, 1),
		strings.Replace(row, `"pending":0`, `"pending":0,"private":1`, 1),
		strings.Replace(row, `"pending":0`, `"pending":1`, 1),
		strings.Replace(row, `"pending":0,`, "", 1),
		strings.Replace(row, `"pending":0`, `"pending":0,"pending":0`, 1),
		strings.Replace(row, `"unknown":1`, `"unknown":9007199254740992`, 1),
	} {
		checkProjection(t, bridgeJSON, wrap(bad), "")
	}
}
