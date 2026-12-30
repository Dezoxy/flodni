package daemon

import (
	"encoding/json"
	"flodni/internal/apiauth"
	"flodni/internal/atomicfile"
	"flodni/internal/config"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// handleConfig serves the service and Dashboard admin configuration routes.
func handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" {
		w.Header().Set("Content-Type", "application/json")
		// Both routes report the Plex token source without returning either token.
		current := gc()
		cfg := current.Redacted()
		var comparison *config.SettingsComparison
		if r.Pattern == dashboardAdminConfig {
			// The Dashboard never edits the proxy policy or token store.
			// Scoped saves preserve both settings from disk.
			cfg.AuthJWT = nil
			cfg.AuthTokensFile = ""
			if mode := r.Header.Values("X-Flodni-Settings"); len(mode) == 1 && mode[0] == "compare" {
				comparison = current.EffectiveSettings()
			}
		}
		reply := struct {
			config.Config
			PlexTokenSource string                     `json:"plex_token_source"`
			Comparison      *config.SettingsComparison `json:"effective_settings,omitempty"`
		}{cfg, current.PlexTokenSource(), comparison}
		if comparison != nil {
			// Leave the original form available near Dashboard's 1 MiB limit.
			if data, err := json.Marshal(reply); err == nil && len(data) < 1<<20 {
				_, _ = w.Write(append(data, '\n'))
				return
			}
			reply.Comparison = nil
		}
		_ = json.NewEncoder(w).Encode(reply)
		return
	}
	if r.Method == "POST" {
		var posted struct {
			config.Config
			CatchupEvictNeverPlayed   *bool   `json:"warm_catchup_evict_never_played"`
			PersistSubtitlePlans      *bool   `json:"persist_subtitle_plans"`
			PrepareSubtitlePlansOnAdd *bool   `json:"prepare_subtitle_plans_on_add"`
			SubtitlePlanMaintenance   *bool   `json:"subtitle_plan_maintenance"`
			CacheVolumeQuotaGiB       *int64  `json:"cache_volume_quota_gib"`
			UsenetCacheQuotaMiB       *int64  `json:"usenet_cache_quota_mib"`
			PieceCacheBudgetMiB       *int64  `json:"piece_cache_budget_mib"`
			RollingCacheDir           *string `json:"rolling_cache_dir"`
			DynamicCacheQuota         *bool   `json:"dynamic_cache_quota"`
			UsenetWarmOnAdd           *bool   `json:"usenet_warm_on_add"`
			TorrentImportReadiness    *bool   `json:"torrent_import_readiness"`

			VerifyCacheBlocks config.VerifyBlocksOption `json:"verify_cache_blocks"`
			WarmupDir         *string                   `json:"warmup_dir"`
			WarmupHeadSizeMB  *int64                    `json:"warmup_head_size_mb"`
			WarmupTailSizeMB  *int64                    `json:"warmup_tail_size_mb"`
		}
		if err := json.NewDecoder(r.Body).Decode(&posted); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		newCfg := posted.Config
		// Dashboard saves require a fixed control port for probes after restart.
		if r.Pattern == dashboardAdminConfig && (newCfg.MetricsPort < 1 || newCfg.MetricsPort > 65535) {
			http.Error(w, "metrics_port must be between 1 and 65535", http.StatusBadRequest)
			return
		}
		// No token enforced: any client that reaches the port could choose the token
		// the next start enforces. Setting it needs the environment or the file, so a
		// posted token is refused whatever its value (comparing it with a pending one
		// would answer guesses about that one).
		if err := config.ValidateAllowedHosts(newCfg.AllowedHosts); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if !app.authOn() && newCfg.APIToken != "" {
			refuseOpenPort(w, r, http.StatusForbidden,
				"api_token cannot be set or changed through the API while no token is enforced"+setTokenHint)
			return
		}
		// Same for the Plex token: it is a credential for another system, so with no
		// token enforced a client could not be trusted to replace it, or to point the
		// URL it is sent to somewhere else.
		if !app.authOn() && newCfg.Plex.Token != "" {
			refuseOpenPort(w, r, http.StatusForbidden,
				"plex.token cannot be set or changed through the API while no token is enforced"+setPlexTokenHint)
			return
		}
		// A file that exists but cannot be read or parsed would be replaced by defaults,
		// dropping a token the owner is typing into it. Refused in every mode.
		onDisk, loadErr := config.LoadConfig()
		if loadErr != nil {
			// The cause is logged (path and error class, never file content) so an owner
			// can tell a directory from a syntax error without guessing.
			logger.Warn(fmt.Sprintf("[Config] save refused, config.json is unusable: %v", loadErr), "err", loadErr)
			refuseOpenPort(w, r, http.StatusConflict,
				"config.json cannot be read or parsed; fix it before saving through the API")
			return
		}
		// Keep opt-ins that an older config client does not send.
		newCfg.WarmCatchupEvictNeverPlayed = onDisk.WarmCatchupEvictNeverPlayed
		if posted.CatchupEvictNeverPlayed != nil {
			newCfg.WarmCatchupEvictNeverPlayed = *posted.CatchupEvictNeverPlayed
		}
		newCfg.PersistSubtitlePlans = onDisk.PersistSubtitlePlans
		if posted.PersistSubtitlePlans != nil {
			newCfg.PersistSubtitlePlans = *posted.PersistSubtitlePlans
		}
		newCfg.PrepareSubtitlePlansOnAdd = onDisk.PrepareSubtitlePlansOnAdd
		if posted.PrepareSubtitlePlansOnAdd != nil {
			newCfg.PrepareSubtitlePlansOnAdd = *posted.PrepareSubtitlePlansOnAdd
		}
		// Only the owner editing the file can opt in to maintenance. Keep
		// an edit pending restart even when a client posts the running value.
		if v := posted.SubtitlePlanMaintenance; v != nil && *v != onDisk.SubtitlePlanMaintenance && *v != gc().SubtitlePlanMaintenance {
			http.Error(w, "subtitle_plan_maintenance is startup-only; edit config.json", configValidationStatus(r))
			return
		}
		newCfg.SubtitlePlanMaintenance = onDisk.SubtitlePlanMaintenance
		if v := posted.CacheVolumeQuotaGiB; v != nil && *v != onDisk.CacheVolumeQuotaGiB && *v != gc().CacheVolumeQuotaGiB {
			http.Error(w, "edit cache_volume_quota_gib in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.CacheVolumeQuotaGiB = onDisk.CacheVolumeQuotaGiB
		if v := posted.UsenetCacheQuotaMiB; v != nil && *v != onDisk.UsenetCacheQuotaMiB && *v != gc().UsenetCacheQuotaMiB {
			http.Error(w, "edit usenet_cache_quota_mib in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.UsenetCacheQuotaMiB = onDisk.UsenetCacheQuotaMiB
		if v := posted.PieceCacheBudgetMiB; v != nil && *v != onDisk.PieceCacheBudgetMiB && *v != gc().PieceCacheBudgetMiB {
			http.Error(w, "edit piece_cache_budget_mib in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.PieceCacheBudgetMiB = onDisk.PieceCacheBudgetMiB
		running := gc()
		if v := posted.RollingCacheDir; v != nil && *v != onDisk.RollingCacheDir && *v != running.RollingCacheDir {
			http.Error(w, "edit rolling_cache_dir in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.RollingCacheDir = onDisk.RollingCacheDir
		if v := posted.VerifyCacheBlocks; v.Set && v.Value != onDisk.VerifyCacheBlocks && v.Value != running.VerifyCacheBlocks {
			http.Error(w, "edit verify_cache_blocks in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.VerifyCacheBlocks = onDisk.VerifyCacheBlocks
		strict := onDisk.VerifyCacheBlocks || running.VerifyCacheBlocks
		newCfg.WarmupDir = windowSetting(posted.WarmupDir, onDisk.WarmupDir, running.WarmupDir, strict)
		newCfg.WarmupHeadSizeMB = windowSetting(posted.WarmupHeadSizeMB, onDisk.WarmupHeadSizeMB, running.WarmupHeadSizeMB, strict)
		newCfg.WarmupTailSizeMB = windowSetting(posted.WarmupTailSizeMB, onDisk.WarmupTailSizeMB, running.WarmupTailSizeMB, strict)
		if v := posted.DynamicCacheQuota; v != nil && *v != onDisk.DynamicCacheQuota && *v != gc().DynamicCacheQuota {
			http.Error(w, "edit dynamic_cache_quota in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.DynamicCacheQuota = onDisk.DynamicCacheQuota
		if v := posted.UsenetWarmOnAdd; v != nil && *v != onDisk.UsenetWarmOnAdd && *v != gc().UsenetWarmOnAdd {
			http.Error(w, "edit usenet_warm_on_add in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.UsenetWarmOnAdd = onDisk.UsenetWarmOnAdd
		if v := posted.TorrentImportReadiness; v != nil && *v != onDisk.TorrentImportReadiness && *v != gc().TorrentImportReadiness {
			http.Error(w, "edit torrent_import_readiness in config.json and restart", configValidationStatus(r))
			return
		}
		newCfg.TorrentImportReadiness = onDisk.TorrentImportReadiness
		// Scoped mode holds the auth settings at the copy read at start (refuseScopedSave).
		// The other modes keep the file's own values, as before.
		scoped := app.auth.Mode() == apiauth.ModeScoped
		if scoped {
			if refuseScopedSave(w, r, &newCfg, &onDisk) {
				return
			}
		} else {
			// A service client may post the running auth_jwt block after an
			// owner edits the file. Preserve the file's policy for the next start.
			if newCfg.AuthJWT != nil && !newCfg.AuthJWT.Same(onDisk.AuthJWT) && !newCfg.AuthJWT.Same(gc().AuthJWT) {
				refuseOpenPort(w, r, http.StatusForbidden, "auth_jwt is startup-only; edit config.json")
				return
			}
			newCfg.AuthJWT = onDisk.AuthJWT
			// A service client can also return the running token path, which
			// may come from the environment. Always keep the path on disk.
			if p := newCfg.AuthTokensFile; p != "" && p != onDisk.FileAuthTokensFile() && p != gc().AuthTokensFile {
				refuseOpenPort(w, r, http.StatusForbidden, "auth_tokens_file is startup-only; edit config.json, then restart flodni")
				return
			}
			newCfg.AuthTokensFile = onDisk.FileAuthTokensFile()
		}
		if !app.authOn() {
			// allowed_hosts is the same kind of setting, and gostorm_url feeds the engine's
			// list, so the derived list is gated, not each field: a client could clear or
			// widen what the next start enforces. A post that leaves it as it is saves as before.
			if onDisk.HostsSaveChanged(&newCfg, gc()) {
				refuseOpenPort(w, r, http.StatusForbidden,
					"allowed_hosts and the gostorm_url host cannot be changed through the API while no token is enforced: "+
						"set them through MKV_PROXY_ALLOWED_HOSTS or by editing config.json, then restart flodni")
				return
			}
			// Keep the token the file holds now, not the one read at start: the owner may
			// have added one by hand and not restarted yet.
			newCfg.APIToken = onDisk.ResolveAPIToken("")
			if plexURLChanged(newCfg.Plex.URL, onDisk.Plex.URL) {
				refuseOpenPort(w, r, http.StatusForbidden,
					"plex.url cannot be changed through the API while no token is enforced"+setPlexTokenHint)
				return
			}
		} else if !scoped {
			// GET redacts the token. An empty value preserves the file token.
			newCfg.APIToken = gc().ResolveAPIToken(newCfg.APIToken)
		}
		// Preserve the file's host list when the environment overrides it.
		// The open path has already called HostsSaveChanged.
		if app.authOn() {
			onDisk.HostsSaveChanged(&newCfg, gc())
		}
		// Require the token again when changing the Plex origin so a client
		// cannot redirect the stored credential to a host of its choosing.
		if newCfg.Plex.Token == "" && onDisk.Plex.Token != "" && plexURLChanged(newCfg.Plex.URL, onDisk.Plex.URL) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "re-enter the Plex token when changing plex.url"})
			return
		}
		// An empty Plex token keeps the file's current value, including any
		// hand edit. Never copy an environment token into the file.
		newCfg.Plex.Token = onDisk.ResolvePlexToken(newCfg.Plex.Token)
		// Paths that came from the command line are not written to the
		// file: keep what the file had.
		if newCfg.PhysicalSourcePath == physicalSourcePath {
			newCfg.PhysicalSourcePath = onDisk.PhysicalSourcePath
		}
		if newCfg.FuseMountPath == virtualMountPath {
			newCfg.FuseMountPath = onDisk.FuseMountPath
		}
		// Update file
		data, _ := json.MarshalIndent(newCfg, "", "  ")
		// A save must never write a file the next start refuses: prove the bytes load.
		if err := checkLoadable(data); err != nil {
			logger.Warn(fmt.Sprintf("[Config] save refused, the result would not load: %v", err), "err", err)
			refuseOpenPort(w, r, http.StatusBadRequest, "the saved settings would not load back; nothing was written")
			return
		}
		if err := atomicfile.WriteFileKeepMode(gc().ConfigPath, data, 0600); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		// Reload in memory (V1.4.0 Live Update)
		cfg, err := config.LoadConfig()
		if err != nil {
			http.Error(w, "saved, but the file no longer loads: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// A save must not reintroduce a path other than the mounted one.
		_ = applyEffectivePaths(&cfg, physicalSourcePath, virtualMountPath)
		// RootPath comes from -path at startup, not from the file; without it
		// GetStateDir falls back to /home/pi/STATE after every save.
		cfg.RootPath = gc().RootPath
		// Keep reporting the running values while file edits await restart.
		cfg.UsenetCacheQuotaMiB = gc().UsenetCacheQuotaMiB
		cfg.PieceCacheBudgetMiB = gc().PieceCacheBudgetMiB
		cfg.RollingCacheDir = running.RollingCacheDir
		if running.VerifyCacheBlocks || cfg.VerifyCacheBlocks {
			cfg.WarmupDir = running.WarmupDir
			cfg.WarmupHeadSizeMB = running.WarmupHeadSizeMB
			cfg.WarmupTailSizeMB = running.WarmupTailSizeMB
		}
		cfg.VerifyCacheBlocks = running.VerifyCacheBlocks
		cfg.DynamicCacheQuota = gc().DynamicCacheQuota
		cfg.UsenetWarmOnAdd = gc().UsenetWarmOnAdd
		cfg.TorrentImportReadiness = gc().TorrentImportReadiness
		cfg.KeepStartupSettings(running)
		globalConfig.Store(&cfg)
		applyLogConfig()
		logger.Info("[Config] Updated via Dashboard API")
		w.WriteHeader(200)
	}
}

// A pending verification change can depend on a new directory or window
// size. Preserve that edit when a client omits the field or echoes the
// running setting. Without verification, keep the full-replacement API.
func windowSetting[T comparable](posted *T, onDisk, running T, strict bool) T {
	if strict && (posted == nil || *posted == running) {
		return onDisk
	}
	if posted != nil {
		return *posted
	}
	var zero T
	return zero
}

// The Dashboard treats 403 as loss of admin access. A rejected setting
// leaves access intact. Keep the existing service API's refusal code.
func configValidationStatus(r *http.Request) int {
	if r.Pattern == dashboardAdminConfig {
		return http.StatusBadRequest
	}
	return http.StatusForbidden
}

// refuseScopedSave protects startup-only authentication settings (ADR 0004).
// Neither a bearer admin nor a proxy user can install credentials or an issuer.
// Service clients may post running values. Dashboard omits the JWT policy
// and leaves the token path blank. Both saves preserve pending edits on disk.
// Scoped mode also requires an unset api_token and a loopback gostorm_url.
// It reports whether it answered.
func refuseScopedSave(w http.ResponseWriter, r *http.Request, newCfg *config.Config, onDisk *config.Config) bool {
	run := gc()
	switch {
	case newCfg.APIToken != "":
		refuseOpenPort(w, r, configValidationStatus(r), "api_token is startup-only in scoped mode; it must stay unset (remove it from config.json)")
		return true
	case newCfg.AuthTokensFile != "" && newCfg.AuthTokensFile != onDisk.FileAuthTokensFile() && newCfg.AuthTokensFile != run.AuthTokensFile:
		refuseOpenPort(w, r, configValidationStatus(r), "auth_tokens_file is startup-only; edit config.json, then restart flodni")
		return true
	case newCfg.AuthJWT != nil && !newCfg.AuthJWT.Same(onDisk.AuthJWT) && !newCfg.AuthJWT.Same(run.AuthJWT):
		refuseOpenPort(w, r, configValidationStatus(r), "auth_jwt is startup-only; edit config.json")
		return true
	case newCfg.AuthPanelHTTPS != onDisk.AuthPanelHTTPS && newCfg.AuthPanelHTTPS != run.AuthPanelHTTPS:
		refuseOpenPort(w, r, configValidationStatus(r), "auth_panel_https is startup-only; edit config.json, then restart flodni")
		return true
	}
	if newCfg.GoStormBaseURL == "" {
		// A partial post leaves it out: keep the running value (loopback, or the start
		// refused), never write an empty one the next start would refuse.
		newCfg.GoStormBaseURL = run.GoStormBaseURL
	}
	if u := newCfg.GoStormBaseURL; u != "" {
		if err := apiauth.RequireLoopback(u); err != nil {
			refuseOpenPort(w, r, configValidationStatus(r), "gostorm_url must stay a loopback address in scoped mode: the engine is called without a credential")
			return true
		}
	}
	newCfg.APIToken = run.ResolveAPIToken("")
	newCfg.AuthTokensFile = onDisk.FileAuthTokensFile()
	newCfg.AuthJWT = onDisk.AuthJWT
	newCfg.AuthPanelHTTPS = onDisk.AuthPanelHTTPS
	return false
}

// checkLoadable is config.CheckLoadable; a test replaces it to force a refusal,
// because the strip no longer lets a real input fail.
var checkLoadable = config.CheckLoadable

// setTokenHint says where a token is set when the API may not set it.
const setTokenHint = ": set api_token through the FLODNI_API_TOKEN environment variable " +
	"or by editing config.json, then restart flodni"

// setPlexTokenHint says where the Plex settings are set when the API may not set them.
const setPlexTokenHint = ": set plex.token through the FLODNI_PLEX_TOKEN environment variable " +
	"or plex.url and plex.token by editing config.json, then restart flodni"

// plexURLChanged reports whether posted points the Plex token somewhere else than
// stored: a different scheme, host or port. An empty post sends the token nowhere.
func plexURLChanged(posted, stored string) bool {
	if posted == "" {
		return false
	}
	origin := func(s string) string {
		u, err := url.Parse(strings.TrimSpace(s))
		if err != nil || u.Host == "" {
			return strings.ToLower(strings.TrimRight(strings.TrimSpace(s), "/"))
		}
		return strings.ToLower(u.Scheme + "://" + u.Host)
	}
	return origin(posted) != origin(stored)
}

// refuseOpenPort answers a refused open-port request with a JSON error and logs it the
// way the bearer middleware logs a 401 (method, path, address).
func refuseOpenPort(w http.ResponseWriter, r *http.Request, status int, msg string) {
	logger.Warn(fmt.Sprintf("[Auth] refused %s %s from %s: %s", r.Method, r.URL.Path, r.RemoteAddr, msg),
		"method", r.Method, "path", r.URL.Path, "remote", r.RemoteAddr, "status", status)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// restartSelf asks the process to stop gracefully; a test replaces it.
var restartSelf = func() {
	go func() {
		time.Sleep(150 * time.Millisecond)
		p, _ := os.FindProcess(os.Getpid())
		if err := p.Signal(syscall.SIGTERM); err != nil {
			logger.Warn(fmt.Sprintf("WARNING: restart requested but SIGTERM to self failed: %v", err), "err", err)
		}
	}()
}

// handleRestart serves POST /api/restart.
func handleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	if !app.authOn() {
		refuseOpenPort(w, r, http.StatusForbidden, "restart is refused while no token is enforced"+setTokenHint)
		return
	}
	// Retire this process before the Dashboard can receive the acknowledgement
	// and probe for its replacement, including during the delay before SIGTERM.
	restartRequested.Store(true)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write([]byte(`{"ok":true}`))
	// Flush response before exiting
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	// Graceful shutdown, then exit with restartExitCode: systemd restarts on any
	// code, and the Docker entrypoint's supervision loop restarts only on this one.
	restartSelf()
}
