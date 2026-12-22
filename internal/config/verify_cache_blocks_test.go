package config

import (
	"strings"
	"testing"
)

func TestVerifyCacheBlocksRefusesInvalidSettings(t *testing.T) {
	for _, tc := range []struct {
		body string
		key  string
	}{
		{`{"verify_cache_blocks":"private-value"}`, "verify_cache_blocks"},
		{`{"verify_cache_blocks":1}`, "verify_cache_blocks"},
		{`{"verify_cache_blocks":null}`, "verify_cache_blocks"},
		{`{"verify_cache_blocks":true,"verify_cache_blocks":false}`, "verify_cache_blocks"},
		{`{"verify_cache_blocks":true}`, "warmup_dir"},
		{`{"verify_cache_blocks":true,"warmup_dir":"  "}`, "warmup_dir"},
		{`{"verify_cache_blocks":true,"warmup_dir":"/"}`, "warmup_dir"},
		{`{"verify_cache_blocks":true,"warmup_dir":"private-value\u0000"}`, "warmup_dir"},
		{`{"verify_cache_blocks":true,"warmup_dir":"private-value","warmup_head_size_mb":-1}`, "warmup_head_size_mb"},
		{`{"verify_cache_blocks":true,"warmup_dir":"private-value","warmup_tail_size_mb":-1}`, "warmup_tail_size_mb"},
		{`{"verify_cache_blocks":true,"warmup_dir":"private-value","warmup_head_size_mb":4097}`, "warmup_head_size_mb"},
		{`{"verify_cache_blocks":true,"warmup_dir":"private-value","warmup_tail_size_mb":4097}`, "warmup_tail_size_mb"},
	} {
		_, loadErr := loadWithErr(t, tc.body)
		for op, err := range map[string]error{"load": loadErr, "save": CheckLoadable([]byte(tc.body))} {
			if err == nil || !strings.Contains(err.Error(), tc.key) || strings.Contains(err.Error(), "private-value") {
				t.Errorf("%s: want refusal naming %s without the value, got %v", op, tc.key, err)
			}
		}
	}
}

func TestVerifyCacheBlocksDefaultsAndBounds(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{}`, false},
		{`{"verify_cache_blocks":false,"warmup_head_size_mb":4097}`, false},
		{`{"verify_cache_blocks":true,"warmup_dir":"cache"}`, true},
		{`{"verify_cache_blocks":true,"warmup_dir":"/cache","warmup_head_size_mb":0,"warmup_tail_size_mb":0}`, true},
		{`{"verify_cache_blocks":true,"warmup_dir":"/cache","warmup_head_size_mb":4096,"warmup_tail_size_mb":4096}`, true},
	} {
		c := loadWith(t, tc.body)
		if c.VerifyCacheBlocks != tc.want || len(c.UnknownKeys()) != 0 {
			t.Errorf("%s: verify=%v, unknown keys=%v", tc.body, c.VerifyCacheBlocks, c.UnknownKeys())
		}
		if err := CheckLoadable([]byte(tc.body)); err != nil {
			t.Errorf("%s: save: %v", tc.body, err)
		}
	}
}
