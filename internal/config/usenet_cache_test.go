package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUsenetCacheQuotaFileSetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("MKV_PROXY_CONFIG_PATH", path)
	for _, tc := range []struct {
		name, body string
		want       int64
	}{
		{"absent", `{}`, 0},
		{"zero", `{"usenet_cache_quota_mib":0}`, 0},
		{"enabled", `{"usenet_cache_quota_mib":192}`, 192},
		{"negative", `{"usenet_cache_quota_mib":-3}`, -3},
		{"fractional", `{"usenet_cache_quota_mib":1.5}`, -1},
		{"out of range", `{"usenet_cache_quota_mib":9223372036854775808}`, -1},
		{"wrong type", `{"usenet_cache_quota_mib":"invalid value"}`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.UsenetCacheQuotaMiB != tc.want || len(cfg.UnknownKeys()) != 0 {
				t.Fatalf("quota = %d, want %d; unknown keys = %v", cfg.UsenetCacheQuotaMiB, tc.want, cfg.UnknownKeys())
			}
		})
	}
	// The optional quota must never hide an actual auth configuration error.
	if err := os.WriteFile(path, []byte(`{"usenet_cache_quota_mib":false,"api_token":123}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(); err == nil {
		t.Fatal("an invalid API token type did not fail the load")
	}
}
