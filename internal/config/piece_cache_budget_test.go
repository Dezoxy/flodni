package config

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

func TestPieceCacheBudgetRejectsInvalidValues(t *testing.T) {
	for _, value := range []string{"-1", strconv.FormatInt((math.MaxInt64>>20)+1, 10), "1.5", `"invalid"`} {
		body := `{"piece_cache_budget_mib":` + value + "}"
		if _, err := loadWithErr(t, body); err == nil || !strings.Contains(err.Error(), "piece_cache_budget_mib") {
			t.Errorf("load %s: got %v, want refusal naming the setting", value, err)
		}
		if err := CheckLoadable([]byte(body)); err == nil {
			t.Errorf("save accepted %s", value)
		}
	}
}

func TestPieceCacheBudgetFileSetting(t *testing.T) {
	for _, tc := range []struct {
		body string
		want int64
	}{
		{`{}`, 0},
		{`{"piece_cache_budget_mib":0}`, 0},
		{`{"piece_cache_budget_mib":1}`, 1},
		{`{"piece_cache_budget_mib":8796093022207}`, math.MaxInt64 >> 20},
	} {
		c := loadWith(t, tc.body)
		if got := c.PieceCacheBudgetMiB; got != tc.want || len(c.UnknownKeys()) != 0 {
			t.Errorf("%s: got %d, want %d, unknown keys %v", tc.body, got, tc.want, c.UnknownKeys())
		}
		if err := CheckLoadable([]byte(tc.body)); err != nil {
			t.Errorf("save %s: %v", tc.body, err)
		}
	}
}
