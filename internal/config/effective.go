package config

import (
	"encoding/json"
	"flodni/internal/flog"
	"log/slog"
	"maps"
	"strings"
)

// SettingsComparison is separate from the editable configuration. Only these
// numeric settings, switches, log choices and address override flags are safe
// to compare. Never put free text or credentials in the projection.
type SettingsComparison struct {
	Fields        map[string]SettingComparison `json:"fields"`
	GoStormURLEnv bool                         `json:"gostorm_url_env"`
	PlexURLEnv    bool                         `json:"plex_url_env"`
}

type SettingComparison struct {
	Saved       any    `json:"saved"`
	SavedSource string `json:"saved_source"`
	Running     any    `json:"running"`
	Source      string `json:"source"`
}

// Keep presence across repeated keys. encoding/json ignores a later null
// when decoding into a scalar, so it must not erase the earlier source.
type settingPresent bool

func (p *settingPresent) UnmarshalJSON(raw []byte) error {
	if string(raw) != "null" {
		*p = true
	}
	return nil
}

func noteSetting(provided map[string]bool, key string, raw json.RawMessage) {
	if !strings.EqualFold(key, "plex") {
		if !strings.Contains(key, ".") {
			provided[key] = true
		}
		return
	}
	var ids struct {
		Movies settingPresent `json:"library_id"`
		TV     settingPresent `json:"tv_library_id"`
	}
	if json.Unmarshal(raw, &ids) == nil {
		if ids.Movies {
			provided["plex.library_id"] = true
		}
		if ids.TV {
			provided["plex.tv_library_id"] = true
		}
	}
}

func (c *Config) compareSettings(file *Config, provided, env map[string]bool) {
	rows := make(map[string]SettingComparison)
	add := func(key string, saved, running any) {
		source := "default"
		for name := range provided {
			if strings.EqualFold(name, key) {
				source = "file"
				break
			}
		}
		row := SettingComparison{Saved: saved, SavedSource: source, Running: running, Source: source}
		if env[key] {
			row.Source = "env"
		}
		rows[key] = row
	}
	level := strings.ToUpper(strings.TrimSpace(file.LogLevel))
	switch level {
	case "INFO", "DEBUG", "ERROR", "WARN":
	default:
		level = "Other"
	}
	running := "INFO"
	if flog.ParseLevel(c.LogLevel) == slog.LevelDebug {
		running = "DEBUG"
	}
	add("log_level", level, running)
	add("read_ahead_budget_mb", file.ReadAheadBudgetMB, c.ReadAheadBudget/(1024*1024))
	add("streaming_threshold_kb", file.StreamingThresholdKB, c.StreamingThreshold/1024)
	add("warm_catchup_evict_never_played", file.WarmCatchupEvictNeverPlayed, c.WarmCatchupEvictNeverPlayed)
	add("master_concurrency_limit", file.MasterConcurrencyLimit, c.MasterConcurrencyLimit)
	add("metrics_port", file.MetricsPort, c.MetricsPort)
	add("disk_warmup_quota_gb", file.DiskWarmupQuotaGB, c.DiskWarmupQuotaGB)
	add("hide_embedded_subtitles", file.HideEmbeddedSubtitles, c.HideEmbeddedSubtitles)
	add("persist_subtitle_plans", file.PersistSubtitlePlans, c.PersistSubtitlePlans)
	add("prepare_subtitle_plans_on_add", file.PrepareSubtitlePlansOnAdd, c.PrepareSubtitlePlansOnAdd)
	add("plex.library_id", file.Plex.LibraryID, c.Plex.LibraryID)
	add("plex.tv_library_id", file.Plex.TVLibraryID, c.Plex.TVLibraryID)
	c.comparison = &SettingsComparison{Fields: rows, GoStormURLEnv: env["gostorm_url"], PlexURLEnv: env["plex.url"]}
}

// EffectiveSettings returns the last successfully loaded file and the
// effective settings for this process. No new file or environment reads.
func (c *Config) EffectiveSettings() *SettingsComparison {
	if c.comparison == nil {
		return nil
	}
	result := *c.comparison
	result.Fields = maps.Clone(result.Fields)
	return &result
}

// KeepStartupSettings carries the original process values through a reload.
// In particular, request slots retain the startup limit even when new cache
// priority decisions can use the newly loaded limit.
func (c *Config) KeepStartupSettings(previous *Config) {
	next := c.EffectiveSettings()
	if next == nil {
		return
	}
	for _, key := range []string{"master_concurrency_limit", "metrics_port", "disk_warmup_quota_gb",
		"hide_embedded_subtitles", "persist_subtitle_plans", "prepare_subtitle_plans_on_add",
		"plex.library_id", "plex.tv_library_id"} {
		if previous.comparison == nil {
			delete(next.Fields, key)
			continue
		}
		old, known := previous.comparison.Fields[key]
		if !known {
			delete(next.Fields, key)
			continue
		}
		row := next.Fields[key]
		row.Running, row.Source = old.Running, old.Source
		next.Fields[key] = row
	}
	c.comparison = next
}
