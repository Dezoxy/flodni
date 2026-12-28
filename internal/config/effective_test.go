package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEffectiveSettings(t *testing.T) {
	clearPlexEnv(t)
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("MKV_PROXY_CONFIG_PATH", path)
	t.Setenv("MKV_PROXY_CONCURRENCY", "bad")
	t.Setenv("MKV_PROXY_READ_AHEAD_BUDGET", "invalid")
	t.Setenv("MKV_PROXY_LOG_LEVEL", "")
	t.Setenv("MKV_PROXY_GOSTORM_URL", "")
	load := func(body string) Config {
		t.Helper()
		if body != "" {
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	check := func(cfg Config, key string, saved, running any, savedSource, source string) {
		t.Helper()
		got := cfg.EffectiveSettings().Fields[key]
		if got.Saved != saved || got.Running != running || got.SavedSource != savedSource || got.Source != source {
			t.Errorf("%s = %+v, want %v (%s) and %v (%s)", key, got, saved, savedSource, running, source)
		}
	}
	start := load("")
	check(start, "master_concurrency_limit", 25, 25, "default", "default")
	check(start, "read_ahead_budget_mb", int64(256), int64(256), "default", "default")
	check(start, "hide_embedded_subtitles", false, false, "default", "default")
	t.Setenv("MKV_PROXY_CONCURRENCY", "25")
	t.Setenv("MKV_PROXY_READ_AHEAD_BUDGET", "8MB")
	t.Setenv("MKV_PROXY_LOG_LEVEL", "private")
	t.Setenv("MKV_PROXY_GOSTORM_URL", "private")
	t.Setenv("FLODNI_PLEX_URL", "private")
	t.Setenv("FLODNI_PLEX_TOKEN", "private")
	cfg := load(`{"master_concurrency_limit":25,"READ_AHEAD_BUDGET_MB":128,"streaming_threshold_kb":null,
 "log_level":"ERROR","disk_warmup_quota_gb":15,"hide_embedded_subtitles":false,
 "physical_source_path":"private","plex":{"library_id":3,"token":"private"} }`)
	check(cfg, "master_concurrency_limit", 25, 25, "file", "env")
	check(cfg, "read_ahead_budget_mb", int64(128), int64(16), "file", "env")
	check(cfg, "streaming_threshold_kb", int64(128), int64(128), "default", "default")
	check(cfg, "log_level", "ERROR", "INFO", "file", "env")
	check(cfg, "hide_embedded_subtitles", false, false, "file", "file")
	check(cfg, "plex.library_id", 3, 3, "file", "file")
	check(cfg, "plex.tv_library_id", 0, 0, "default", "default")
	if !cfg.EffectiveSettings().GoStormURLEnv || !cfg.EffectiveSettings().PlexURLEnv {
		t.Fatal("missing environment flags")
	}
	checkSafe := func(c Config) {
		t.Helper()
		data, err := json.Marshal(c.EffectiveSettings())
		if err != nil || strings.Contains(string(data), "private") || strings.Contains(string(data), "token") {
			t.Fatal("unsafe comparison")
		}
		data, err = json.Marshal(c)
		if err != nil || strings.Contains(string(data), "saved_source") {
			t.Fatal("comparison in normal config")
		}
	}
	checkSafe(cfg)
	t.Setenv("MKV_PROXY_CONCURRENCY", "")
	t.Setenv("MKV_PROXY_READ_AHEAD_BUDGET", "")
	t.Setenv("MKV_PROXY_LOG_LEVEL", "")
	next := load(`{"master_concurrency_limit":30,"metrics_port":9081,"disk_warmup_quota_gb":22,
 "streaming_threshold_kb":0,"log_level":"private","hide_embedded_subtitles":true,
 "warm_catchup_evict_never_played":true,"plex":{"library_id":0,"tv_library_id":4}}`)
	next.KeepStartupSettings(&cfg)
	check(next, "metrics_port", 9081, 9080, "file", "default")
	check(next, "disk_warmup_quota_gb", int64(22), int64(15), "file", "file")
	check(next, "master_concurrency_limit", 30, 25, "file", "env")
	check(next, "hide_embedded_subtitles", true, false, "file", "file")
	check(next, "warm_catchup_evict_never_played", true, true, "file", "file")
	check(next, "streaming_threshold_kb", int64(0), int64(0), "file", "file")
	check(next, "log_level", "Other", "INFO", "file", "file")
	check(next, "plex.library_id", 0, 3, "file", "file")
	check(next, "plex.tv_library_id", 4, 0, "file", "default")
	checkSafe(next)
	again := load("")
	again.KeepStartupSettings(&next)
	check(again, "metrics_port", 9081, 9080, "file", "default")
	check(cfg, "metrics_port", 9080, 9080, "default", "default")
	restarted := load("")
	check(restarted, "metrics_port", 9081, 9081, "file", "file")
	if (&Config{}).EffectiveSettings() != nil {
		t.Fatal("invented settings for unknown config")
	}
}

func TestEffectiveSourcesMatchDecodedInputs(t *testing.T) {
	clearPlexEnv(t)
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("MKV_PROXY_CONFIG_PATH", path)
	if err := os.WriteFile(path, []byte(`{"\u017ftreaming_threshold_kb":42,"plex":{"library_id":9,"library_id":null}}`), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StreamingThresholdKB != 42 || cfg.Plex.LibraryID != 9 {
		t.Fatal("unexpected decoded inputs")
	}
	snapshot := cfg.EffectiveSettings()
	for _, key := range []string{"streaming_threshold_kb", "plex.library_id"} {
		if snapshot.Fields[key].SavedSource != "file" {
			t.Errorf("%s not attributed to its file", key)
		}
		delete(snapshot.Fields, key)
		if _, ok := cfg.EffectiveSettings().Fields[key]; !ok {
			t.Error("exposed mutable startup data")
		}
	}
	cfg.KeepStartupSettings(&Config{})
	if _, ok := cfg.EffectiveSettings().Fields["metrics_port"]; ok {
		t.Fatal("invented startup port")
	}
}
