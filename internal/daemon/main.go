package daemon

import (
	"context"
	"errors"
	"flag"
	"flodni/internal/apiauth"
	"flodni/internal/atomicfile"
	"flodni/internal/cache"
	"flodni/internal/catalog"
	"flodni/internal/catalog/mediaserver"
	"flodni/internal/config"
	"flodni/internal/flog"
	server "flodni/internal/gostorm"
	"flodni/internal/gostorm/native"
	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr"
	torrstor "flodni/internal/gostorm/torr/storage/torrstor"
	"flodni/internal/gostorm/web/api"
	"flodni/internal/library"
	"flodni/internal/lockmgr"
	"flodni/internal/metadb"
	"flodni/internal/opentracker"
	"flodni/internal/ratelimit"
	"flodni/internal/readahead"
	"flodni/internal/redact"
	"flodni/internal/registry"
	"flodni/internal/tlsverify"
	"flodni/internal/tuner"
	"flodni/internal/vfs"
	"flodni/internal/warmer"
	"flodni/internal/warmup"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/cpu"

	"github.com/anacrolix/torrent"
	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// --- CONFIGURAZIONE (V71-Zero-Latency) ---
// Note: Configuration is now handled entirely by config.go via globalConfig
// Constants removed to ensure single source of truth

// Startup log lines operators grep for; tests pin them.
const (
	stateDBActiveFmt     = "[StateDB] Active: %s"
	stateDBOpenFailedFmt = "WARNING: Failed to open StateDB: %v (falling back to JSON)"
	fuseMountedFmt       = "FUSE mounted at %s with VirtualMkvRoot, all systems active"
)

var logger = flog.New(os.Stdout, "GoProxy", true)

// masterDataSemaphore limits concurrent data operations (Native, HTTP, Prefetch).
var masterDataSemaphore chan struct{}

var startTime = time.Now()
var metaCache *cache.LRUCache
var raCache = readahead.New(readahead.Config{
	Base:            func() int64 { return gc().ReadAheadBase },
	Budget:          func() int64 { return gc().ReadAheadBudget },
	Logf:            func(format string, args ...any) { flog.Printf(logger, format, args...) },
	Go:              safeGo,
	PlayerOff:       raPlayerOff,
	PlaybackOffsets: playbackOffsets,
	Displaced:       rollingDisplaced,
})

// raPlayerOff tells the read-ahead cache where a path's player is: the offset the pump
// follows for the path (the larger when two primaries exist), found whenever a primary handle
// exists: a player at offset 0 is a player.
func raPlayerOff(path string) (int64, bool) { return primaryFollowOffsetFound(path) }

// engineReadyBound is how long start-up waits for the engine before it goes on.
const engineReadyBound = 60 * time.Second

var globalRateLimiter *ratelimit.RateLimiter
var globalLockManager *lockmgr.LockManager
var globalDirCache *vfs.DirCache

var nativeBridge engineBridge

var globalCleanupManager *CleanupManager
var globalTorrentRemover *TorrentRemover
var globalConfig atomic.Pointer[config.Config]

func gc() *config.Config { return globalConfig.Load() }

// applyLogConfig sets the process-wide log level and format from the
// configuration (log_level, log_format). Config validation already turns an
// unknown format into "text", so an error here is only a belt.
func applyLogConfig() {
	if err := flog.Configure(gc().LogFormat, gc().LogLevel); err != nil {
		logger.Warn("WARNING: " + err.Error())
	}
}

func GetEffectiveConcurrencyLimit() int {
	return gc().MasterConcurrencyLimit
}

var tailFillTargets sync.Map // path -> tailFillTarget

// StateDB is the optional SQLite backend for persistent state.
var stateDB *metadb.DB
var replacementRecovery *library.ReplacementRecovery

var physicalSourcePath string
var virtualMountPath string

var backgroundStopChan = make(chan struct{})
var backgroundStopOnce sync.Once

// restartExitCode signals an API restart request. The Docker entrypoint
// restarts only on this code. Keep in sync with docker-entrypoint.sh.
const restartExitCode = 75

var restartRequested atomic.Bool

// readBufferPool size matches Config.ReadAheadBase (set in main).
var readBufferPool *sync.Pool

var fetchFlightDedupCount atomic.Int64

// fuseShortReadCount counts reads served to FUSE with fewer bytes than requested, away from EOF.
// FUSE runs on the kernel page cache here (no direct_io, see the mount options in main()), so the
// kernel zero-fills the rest of the page and marks it uptodate: that region then serves zeros
// silently. A short read is therefore data corruption, not a slow read, and must stay visible.
var fuseShortReadCount atomic.Int64

// Outcome of the refill in Read: repaired = the gap was filled and the read served whole,
// failed = it could not be, and EIO was returned rather than caching a zero-filled page.
var fuseShortReadRepaired atomic.Int64
var fuseShortReadFailed atomic.Int64

var fuseReadTimeouts atomic.Int64

// Bound cooperative waits across the whole request, including retries and refills.
const (
	fuseScanReadBudget     = 8 * time.Second
	fusePlaybackReadBudget = 20 * time.Second
	fuseScanRetryGuard     = 10 * time.Second
)

// A blocked FUSE read puts smbd in D-state, which is why fetch timeouts were cut to 8s in
// V283; the refill must stay well inside that budget rather than stacking another 8s on top.
const (
	shortReadRefillAttempts = 2
	shortReadRefillBudget   = 4 * time.Second
)

type fetchFlight struct {
	done chan struct{} // closed by the leader once its result is in raCache
}

// OpenTracker: contatori O(1) per handle aperti (per hash e per path).
// Permette query rapide da cleanup e priority timer senza scansionare activeHandles.
var globalOpenTracker = opentracker.New()

// Serializes concurrent pump creation for the same file.
var pumpCreationMu sync.Mutex

// safeGo runs a function in a new goroutine with panic recovery.
func safeGo(fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error(fmt.Sprintf("[PANIC] Background goroutine recovered: %v\n%s", r, debug.Stack()), "r", r)
			}
		}()
		fn()
	}()
}

// checkHardwareSupport warns when the CPU sits below the Raspberry Pi 4's effective floor.
// On amd64 that means AVX2: any x86_64 CPU without it (everything before ~2013, Haswell/
// Excavator) forces Go's crypto/sha1 onto its slowest pure-scalar path, and full-swarm piece
// verification struggles to keep up with real playback bitrates - the failure mode diagnosed
// on a 2008 Core2Quad (100% CPU, stutter, no hardware acceleration to fall back on). It is a
// warning, not a gate: the operator decides whether the machine is good enough for their
// bitrates, and a logged reason beats an unexplained stutter. arm64 needs no equivalent check:
// NEON is mandatory in every ARMv8-A chip, so any real arm64 CPU - including the Pi4's own
// Cortex-A72 - already clears this floor. Writes to stderr because it runs before the loggers
// exist; systemd captures it into the service log either way.
func checkHardwareSupport() {
	if runtime.GOARCH == "amd64" && !cpu.X86.HasAVX2 {
		fmt.Fprintln(os.Stderr, "WARNING: this CPU does not support AVX2 (pre-2013 x86_64: before Intel Haswell / AMD Excavator).")
		fmt.Fprintln(os.Stderr, "WARNING: SHA1 piece verification falls back to its slowest path, which may not sustain real playback bitrates.")
		fmt.Fprintln(os.Stderr, "WARNING: expect high CPU and stuttering on high-bitrate files. Starting anyway.")
	}
}

func Run() {
	if len(os.Args) > 1 && os.Args[1] == "usenet-catalog" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := usenetCatalogMain(ctx, os.Args[2:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	if len(os.Args) > 1 && os.Args[1] == readinessHelperArg {
		os.Exit(readinessHelperMain())
	}
	if len(os.Args) > 1 && os.Args[1] == "subtitle-plans" {
		os.Exit(subtitlePassMain(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, callSubtitlePass))
	}
	if len(os.Args) > 1 && os.Args[1] == "audit-cache" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		code := auditCacheMain(ctx, os.Args[2:], os.Stdout, os.Stderr)
		stop()
		os.Exit(code)
	}
	app = newApp()

	// `flodni healthcheck` is the container health probe: before anything else
	// runs, and without the daemon, the mount or the flags below.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheckMain())
	}

	// `flodni scrub-stubs` is the owner-run pass over existing stubs; it starts no daemon.
	if len(os.Args) > 1 && os.Args[1] == "scrub-stubs" {
		os.Exit(scrubStubsMain(os.Args[2:], os.Stdout, os.Stderr))
	}

	// `flodni trackers` audits and cleans the trackers in config.db, offline.
	if len(os.Args) > 1 && os.Args[1] == "trackers" {
		os.Exit(trackersMain(os.Args[2:], os.Stdout, os.Stderr))
	}

	// `flodni auth new-token` makes a token and its file entry, offline.
	if len(os.Args) > 1 && os.Args[1] == "auth" {
		os.Exit(authMain(os.Args[2:], os.Stdout, os.Stderr))
	}

	checkHardwareSupport()

	var dbPath string
	flag.StringVar(&dbPath, "path", "", "path to database and config")
	flag.Parse()

	// Default --path to the directory containing the binary (portable install)
	if dbPath == "" {
		if exe, err := os.Executable(); err == nil {
			dbPath = filepath.Dir(exe)
		}
	}
	if dbPath != "" {
		if settings.Args == nil {
			settings.Args = &settings.ExecArgs{}
		}
		settings.Args.Path = dbPath
		// settings.Path is what the GoStorm layer actually joins against for config.db,
		// the settings JSON, trackers.txt, accs.db and the blocklist fallback. It was never
		// assigned, so all of those resolved relative to the working directory: under
		// systemd that happens to be the install dir, but in Docker it is the image's
		// WORKDIR, outside every mounted volume - so torrents and GoStorm settings were
		// lost on "docker rm". Migrate anything already written there before switching.
		settings.Path = dbPath
		settings.MigrateFromWorkdir(dbPath)
	}

	source, mount := flag.Arg(0), flag.Arg(1)

	cfg, loadErr := config.LoadConfig()
	if loadErr != nil {
		// A config.json that exists but cannot be read or parsed refuses the start in
		// every mode: the file may name the auth settings, so the daemon cannot go on
		// open with defaults (ADR 0004).
		fmt.Fprintf(os.Stderr, "flodni: refusing to start: %v\n", loadErr)
		os.Exit(1)
	}

	if dbPath != "" {
		// If dbPath is a directory, use it as RootPath; if a file, use its parent.
		if fi, err := os.Stat(dbPath); err == nil && fi.IsDir() {
			cfg.RootPath = dbPath
		} else {
			cfg.RootPath = filepath.Dir(dbPath)
		}
	} else {
		// Default to /home/pi if no flag provided (for backward compat)
		cfg.RootPath = "/home/pi"
	}

	globalConfig.Store(&cfg)
	applyLogConfig()

	// CLI args take precedence; fall back to config.json values if omitted
	if source == "" {
		source = gc().PhysicalSourcePath
	}
	if mount == "" {
		mount = gc().FuseMountPath
	}
	if source == "" || mount == "" {
		fmt.Println("Usage: flodni [--path /path/to/db] <source_path> <mount_path>")
		fmt.Println("  Or set physical_source_path and fuse_mount_path in config.json")
		os.Exit(1)
	}
	physicalSourcePath = source
	virtualMountPath = mount
	// The mounted paths are the only paths: the library writes stubs under
	// PhysicalSourcePath, so it must be the one FUSE serves.
	effCfg := *gc()
	pathWarnings := applyEffectivePaths(&effCfg, source, mount)
	for _, w := range pathWarnings {
		logger.Warn(fmt.Sprintf("WARNING: %s", w), "w", w)
	}
	app.startup.logf = flog.Logf(logger)
	app.startup.noteConfigLoad(pathWarnings)
	globalConfig.Store(&effCfg)

	gc().LogConfig(logger)

	// Decide the auth mode before anything listens. Any refusal stops the start: a
	// bad token file never degrades to open mode (ADR 0004).
	auth, authErr := startAuth(gc(), logger)
	if authErr != nil {
		logger.Error("[Auth] refusing to start: " + authErr.Error())
		fmt.Fprintln(os.Stderr, "refusing to start: "+authErr.Error())
		os.Exit(1)
	}
	app.auth = auth
	app.startup.noteAuth(auth)
	jwtVerifier, jwtErr := startJWT(gc())
	if jwtErr != nil {
		logger.Error("[Auth] refusing to start: " + jwtErr.Error())
		fmt.Fprintln(os.Stderr, "refusing to start: "+jwtErr.Error())
		os.Exit(1)
	}
	app.jwt = jwtVerifier

	// Reconcile before serving the engine, warming caches, migrating legacy
	// rows, or starting any watcher that might prune an interrupted pack.
	if err := InitGlobalInodeMap(GetStateDir(), logger); err != nil {
		logger.Warn(fmt.Sprintf("WARNING: Failed to initialize inode map: %v (falling back to filename hash)", err), "err", err)
	}
	statePath := gc().StateDBPath
	if gc().EnableStateDB {
		if statePath == "" {
			statePath = filepath.Join(GetStateDir(), "tiramisu.db")
		}
		app.startup.note(func(f *startupFacts) { f.stateDBEnabled, f.stateDBPath = true, statePath })
		var err error
		stateDB, err = metadb.New(statePath, logger)
		if err != nil {
			flog.Printf(logger, stateDBOpenFailedFmt, err)
			stateDB = nil
			app.startup.note(func(f *startupFacts) { f.stateDBOpenFailed, f.stateDBMigration = true, migrationFailed })
		}
	}
	replacementRecovery = library.RecoverReplacements(GetStateDir(), filepath.Join(source, "tv"), stateDB, logger)
	api.LibraryChangesPaused = replacementRecovery.Paused

	usenetRuntime, stopUsenet, usenetErr := startUsenet(os.Getenv("FLODNI_USENET_CONFIG"), source, GetStateDir(), auth)
	if usenetErr != nil {
		logger.Error("[Usenet] refusing to start: " + usenetErr.Error())
		fmt.Fprintln(os.Stderr, "refusing to start: "+usenetErr.Error())
		os.Exit(1)
	}
	defer stopUsenet()
	app.usenet = usenetRuntime
	if status := usenetRuntime.status(); status.Degraded {
		logger.Warn("[Usenet] degraded", "reason", status.Reason, "detail", usenetRuntime.detail,
			"ready", status.Ready, "releases", status.Catalog.Releases,
			"invalid", status.Catalog.Invalid, "unloaded", status.Catalog.Unloaded,
			"remnants", status.Catalog.Remnants, "used_bytes", status.Catalog.UsedBytes,
			"limit_bytes", status.Catalog.LimitBytes)
	} else if status.Ready {
		logger.Info("[Usenet] embedded provider enabled", "connections", status.Connections,
			"releases", status.Catalog.Releases, "limit_bytes", status.Catalog.LimitBytes)
	}
	app.cacheVolume = warmup.OpenAllocationGuard(gc().WarmupDir, gc().CacheVolumeQuotaGiB)
	cacheVolume := app.cacheVolume.Snapshot()
	if cacheVolume.Enabled && !cacheVolume.Available {
		logger.Warn("[DiskWarmup] Cannot verify the dedicated cache volume. Cache writes disabled")
	}
	usenetRuntime.openWindowCache(gc(), GetStateDir(), cacheVolume, app.cacheVolume)
	if status := usenetRuntime.windowCache; status.Reason != "" {
		logger.Warn("[Usenet] window cache unavailable", "reason", status.Reason)
	}
	closeCacheVolume := func() {
		usenetRuntime.closeWindowCache()
		_ = app.cacheVolume.Close()
	}
	defer closeCacheVolume()
	if cacheVolume.Available {
		go cacheFilesystem.run(app.cacheVolume.ObserveFilesystem, backgroundStopChan)
	}
	usenetRuntime.startWindowWarmup(gc().UsenetWarmOnAdd)
	defer usenetRuntime.stopWindowWarmup()
	if u := gc().UnknownKeys(); len(u) > 0 {
		// Names only: an old config with a removed key must still start.
		logger.Warn(fmt.Sprintf("[Config] config.json holds keys no setting reads: %s", strings.Join(u, ", ")), "keys", u)
	}

	// Before the engine starts serving streams (Dezoxy fork, see torrstor.BoundedReadahead).
	torrstor.BoundedReadahead = !gc().PumpOnOpen
	startPiecePressure(gc().PieceCacheBudgetMiB<<20, backgroundStopChan)
	configureEngineAuth(auth, gc(), logger)
	server.SetAllowedHosts(gc().EngineAllowedHosts())
	// Keep-alive counters (Reliability step 8, phase a): count the engine's idle
	// closes. Set before the engine and its ticker start. The hook only counts; it
	// changes nothing about when a torrent closes.
	torr.OnIdleClose = countIdleClose
	torr.ConfirmedPlayback = hashConfirmed
	// The engine refuses a restart under playback; only the daemon knows what plays.
	torr.SetPlaybackProbe(confirmedPlayingSessions)
	// Keep-alive (phase b): the engine asks before it closes an idle torrent. The
	// predicate reads the playback state only and never calls into the engine.
	torr.HoldExpiry = keepaliveHold
	// Redial of a dropped only peer (opt-in, off by default): the engine asks when a peer drops.
	torr.RedialDroppedPeer = func() bool { return gc().RedialDroppedPeer }
	torr.RedialPlaybackWaiting = redialPlaybackWaiting
	// Request refill v2 (opt-in, off by default, startup-only): read once, before the engine
	// builds its client.
	torr.EngineRefillV2 = gc().EngineRefillV2
	// Cold-start connection boost (opt-in, off by default, startup-only): read once, before
	// the first torrent wakes.
	torr.EngineColdBoost = gc().EngineColdBoost
	// Tracker certificate verification (on by default): read once, before the engine builds its client.
	torr.TrackerTLSInsecure = gc().TrackerTLSInsecure
	tlsverify.Warn = func(s string) { logger.Warn(s) }
	if w := trackerTLSWarning(gc()); w != "" {
		logger.Warn(w)
	}
	go func() {
		logger.Info("Starting Embedded GoStorm Engine...")
		server.Start() // Starts Web Server on 8090 and Engine
	}()
	// Wait for the engine's client, not a fixed time: a wake before it is up is
	// native.ErrEngineNotReady. Bounded, so an engine that never comes up cannot hold the
	// daemon: then it goes on, as it always did, and a wake stays transient.
	if !torr.WaitEngineReady(engineReadyBound) {
		logger.Warn(fmt.Sprintf("WARNING: the engine was not ready after %s; continuing, wakes answer 'engine not ready' until it is", engineReadyBound), "bound", engineReadyBound.String())
	}

	// Before the cache can evict: the played state it orders victims by. The state
	// database attaches below once it is open.
	fileStates.setProtectionDays(gc().PlayedProtectionDays)
	fileStates.logf = flog.Logf(logger)
	warmup.IsPlayed = fileStates.IsPlayed
	installOpenFileHook() // warmup.IsOpen: quota eviction skips a file a handle holds open
	warmup.OnEvicted = fileStates.OnEvicted
	// Warm on add (idle until warm_on_add is set): a removal cancels it before the
	// torrent's records are forgotten.
	warmPolicyUnavailable.Store(gc().EnableStateDB)
	addWarmer = warmer.New(addWarmerDeps(fileStates, backgroundStopChan))
	warmup.OnHashRemoved = onHashRemoved(addWarmer, fileStates)
	// Before the engine can hash a piece: a piece that fails drops the daemon's copies of it.
	installPieceDropHook()
	warmup.SetEvictionOrder(gc().WarmupEvictionOrder) // "written" unless the owner opted in
	warmup.InitDiskWarmup(warmup.Options{
		VerifyBlocks:      gc().VerifyCacheBlocks,
		ReadSizedVerified: readSizedVerified,
		AllocationGuard:   app.cacheVolume,
		QuotaGB:           gc().DiskWarmupQuotaGB,
		Dir:               gc().WarmupDir,
		HeadMB:            gc().WarmupHeadSizeMB,
		TailMB:            gc().WarmupTailSizeMB,
		TailContext:       backgroundWarmContext,
		TailSkipped:       func() { countWarmPolicySkip(triggerTail, 1) },
	})
	if gc().VerifyCacheBlocks && (!warmup.Started().Active || !warmup.DiskWarmup.ChecksEnabled()) {
		fmt.Fprintln(os.Stderr, "flodni: refusing to start: verified index cache unavailable")
		os.Exit(1)
	}
	stopRolling := startRollingCache(gc().RollingCacheDir, gc().WarmupDir)
	defer stopRolling()
	stopSharedCache := startSharedCache(gc(), cacheVolume, usenetRuntime.windowStore, addWarmer)
	defer stopSharedCache()
	// Index mode (Dezoxy fork): nothing reaches the SSD before its pieces pass their
	// checksum, and scans fetch only the pieces they touch.
	if gc().WarmupDir != "" {
		warmup.RangeVerified = func(hash string, fileID int, off, n int64) bool {
			return torr.PeekTorrent(hash).RangeVerified(fileID, off, n)
		}
		warmup.ReadVerified = func(hash string, fileID int, off int64, dst []byte) bool {
			size, ok := torr.PeekTorrent(hash).CachedResidentFileLength(fileID)
			return ok && copyVerifiedResident(hash, fileID, size, off, dst)
		}
		warmup.PiecesVerified = func(hash string, fileID int, off, n int64) (int, int) {
			return torr.PeekTorrent(hash).VerifiedPieces(fileID, off, n)
		}
		warmup.RequestPieces = func(hash string, fileID int, off, n int64) {
			torr.PeekTorrent(hash).RequestRange(fileID, off, n)
		}
	}
	// Fires synchronously from DiskWarmup's single writeWorker goroutine at the exact moment a
	// head warmup fetch starts/completes - avoids the race where a caller checking IsWarmingUp()
	// right after WriteChunk() returns could read stale state, since WriteChunk only enqueues and
	// returns immediately (see OnWarmupStateChange doc comment in internal/warmup/warmup.go).
	warmup.OnWarmupStateChange = func(hash string, fileID int, active bool) {
		if tr := torr.PeekTorrent(hash); tr != nil && tr.Torrent != nil {
			tr.Torrent.SetWarmupActive(active, fileID)
		}
	}
	// Lets the warmup package pull the tail window itself (EnsureTail); it cannot import
	// the bridge, so the dependency is injected the same way as the callback above.
	warmup.TailFetch = func(hash string, fileID int, off int64, buf []byte) (int, error) {
		if nativeBridge == nil {
			return 0, fmt.Errorf("native bridge unavailable")
		}
		return nativeBridge.FetchBlock(hash, fileID, off, buf)
	}
	go processTraffic.run(backgroundStopChan)

	masterDataSemaphore = make(chan struct{}, gc().MasterConcurrencyLimit)
	startHandleGC()

	// Initialize global helpers
	globalRateLimiter = ratelimit.NewRateLimiter(gc().RateLimitRequestsPerSec, 1*time.Second)
	globalLockManager = lockmgr.NewLockManager(1 * time.Hour)

	poolSize := int(gc().ReadAheadBase)
	if poolSize == 0 {
		poolSize = 16 * 1024 * 1024
	}
	readBufferPool = &sync.Pool{
		New: func() interface{} {
			buf := make([]byte, poolSize)
			return &buf
		},
	}
	logger.Info(fmt.Sprintf("ReadBufferPool initialized with size: %d bytes (matches ReadAheadBase)", poolSize), "pool_size", poolSize)

	// Config is loaded: anchor the raCache recycled-buffer pool to the budget now (at package
	// init gc() was nil, so readahead.New kept the static 32-buffer default).
	raCache.AnchorPoolToConfig()

	catalog.SetRetryDefaults(gc().MaxRetryAttempts, time.Duration(gc().RetryDelayMS)*time.Millisecond)

	nativeClient := native.NewNativeClient()
	nativeBridge = nativeEngine{nativeClient}
	warmWake = nativeClient.WakeStored

	go tuner.Start(context.Background())
	go runStarvedReannounce(context.Background())

	// Metadata LRU cache: capacity from config, 24h TTL.
	metaCache = cache.NewLRUCache(gc().MetadataCacheSize, 24*time.Hour)

	if stateDB != nil {
		var migrationErr error
		if !replacementRecovery.Paused() {
			migrationErr = stateDB.MigrateFromJSON(GetStateDir())
		}
		if err := migrationErr; err != nil {
			logger.Warn(fmt.Sprintf("WARNING: StateDB migration failed: %v (falling back to JSON)", err), "err", err)
			_ = stateDB.Close() // already falling back to JSON
			stateDB = nil
			app.startup.note(func(f *startupFacts) { f.stateDBMigration = migrationFailed })
		} else {
			migration := stateDB.MigrationResult()
			app.startup.note(func(f *startupFacts) { f.stateDBMigration = migration })
			// Wire up DB to InodeMap, then reload from DB (covers boot 2+ where JSON is gone)
			globalInodeMap.SetDB(stateDB)
			if err := globalInodeMap.LoadFromDisk(); err != nil {
				logger.Warn(fmt.Sprintf("WARNING: Failed to reload InodeMap from DB: %v", err), "err", err)
			}
			registry.SetRegistryDB(stateDB)
			webhookStatus.attach(stateDB)
			if err := fileStates.attach(stateDB); err != nil {
				logger.Warn(fmt.Sprintf("WARNING: Failed to load file state: %v (played marks stay in memory, no warm records)", err), "err", err)
			} else if gc().WarmupDir != "" {
				// Index mode only: elsewhere writes are not verified, so nothing is recorded.
				// Wired only after a successful attach, so a record is never held in memory alone.
				fileStates.deliveredAt = warmDeliveredAt
				warmup.OnWindowsCached = fileStates.windowsCached
				go fileStates.runRecorder(backgroundStopChan)
			}
			// V750: Restore playback states from previous sessions
			restorePlaybackStates(stateDB)
			registry.SetStateDir(GetStateDir())
			flog.Printf(logger, stateDBActiveFmt, statePath)

			// V304 ban persistence: restore prior bans (30-day TTL) and persist new ones.
			if ips, err := stateDB.LoadV304Bans(30 * 24 * time.Hour); err != nil {
				logger.Warn(fmt.Sprintf("WARNING: Failed to load V304 bans: %v", err), "err", err)
			} else if len(ips) > 0 {
				torrent.V304LoadBans(ips)
				logger.Info(fmt.Sprintf("[V304] Restored %d persisted peer bans", len(ips)))
			}
			// Reachability outcomes: the readability record at /api/torrents/health
			// reports the counter, so a client can tell a dead release from a slow one.
			native.ReachabilityOutcome = newReachabilityRecorder(stateDB, logger)
			startReadabilityGauge(stateDB, globalInodeMap.LibraryHashCount, backgroundStopChan, logger)

			banDB := stateDB
			torrent.V304SetOnBan(func(ip string) {
				if err := banDB.SaveV304Ban(ip); err != nil {
					logger.Warn(fmt.Sprintf("WARNING: Failed to persist V304 ban for %s: %v", ip, err), "ip", ip, "err", err)
				}
			})
		}
	}

	go registry.StartRegistryWatchdog(backgroundStopChan, replacementRecovery.WithMaintenance)
	policies, policyErr := library.LoadWarmPolicies(stateDB, warmPolicyChanged)
	switch {
	case policyErr != nil:
		logger.Warn("Cannot load release warm policies. Automatic warming is disabled.", "err", policyErr)
	case gc().EnableStateDB && policies == nil:
		logger.Warn("State DB unavailable. Automatic warming is disabled.")
	default:
		warmPolicies.Store(policies)
		warmPolicyUnavailable.Store(false)
	}

	startWebhookStatus(webhookStatus, backgroundStopChan)
	// The library's symlinks into the mount, for a webhook that matches several stubs.
	// Off the webhook's path; idle while plex_path_map is empty.
	go runLinkedWalker(&app.linked, linkedRoots, backgroundStopChan, linkedWalkInterval, linkedWalkDebounce)
	startSwarmSnapshot(engineSwarmSource, backgroundStopChan, logger)
	go runDashboardActivity(backgroundStopChan)
	// MemoryStats reads the recycled-buffer pool anchored above.
	go processEngineHealth.run(backgroundStopChan)
	if net, err := torr.ScrapeNetwork(); err != nil {
		// Fail closed: with a proxy that cannot be used, a scrape would leave from the real address.
		logger.Info(fmt.Sprintf("[Scrape] tracker scrape not started: %v", err), "err", err)
	} else {
		startTrackerScraper(gc(), storedScrapeTargets, torr.ScrapeReady, net, backgroundStopChan, logger)
	}

	finishGlobalInodeMapInit(logger)
	loadedFiles, _, _, _ := GetInodeMapStats()
	app.startup.note(func(f *startupFacts) { f.inodeFilesLoaded = int(loadedFiles) })

	// The dir cache must exist before the startup builder runs: a nil cache there
	// is a panic in a bare goroutine that would kill the process before mount.
	globalDirCache = vfs.NewDirCache(10 * time.Second)

	// Pre-populate cache at startup to improve Plex scan performance.
	cacheBuilder := NewStartupCacheBuilder(source, metaCache, logger)
	cacheBuilder.onDone = app.startup.markScanned
	cacheBuilder.Start()

	globalCleanupManager = NewCleanupManager(logger, metaCache, nativeBridge)
	globalCleanupManager.Start()
	startPumpWatchdog(backgroundStopChan)

	globalTorrentRemover = NewTorrentRemover(logger)

	// The control server's handlers are collected in ctl and registered together by
	// registerControlRoutes, so the route-to-scope tests can drive the real mux.
	var ctl controlHandlers
	ctl.PlexWebhook = handlePlexWebhook

	ctl.Metrics = func(w http.ResponseWriter, r *http.Request) {
		cacheStats := metaCache.Stats()
		cleanupStats := globalCleanupManager.Stats()
		lockStats := globalLockManager.Stats()

		// Get read-ahead buffer stats (for dashboard FUSE Buffer display)
		raTotal, raActive, raEntries := raCache.Stats()
		raStale := raTotal - raActive
		raBudget := gc().ReadAheadBudget
		raPercent := float64(raTotal) / float64(raBudget) * 100
		raActivePercent := float64(raActive) / float64(raBudget) * 100
		raStalePercent := float64(raStale) / float64(raBudget) * 100

		warmupBuckets := warmup.WarmupDurationBucketCounts()
		warmupBucketsJSON := fmt.Sprintf("[%d,%d,%d,%d,%d,%d,%d,%d]",
			warmupBuckets[0], warmupBuckets[1], warmupBuckets[2], warmupBuckets[3],
			warmupBuckets[4], warmupBuckets[5], warmupBuckets[6], warmupBuckets[7])

		// Task 4: hedge counters live per-Torrent on the fork - sum trigger count across active
		// torrents, report circuit breaker as open if any active torrent currently has it tripped.
		var hedgeTriggerTotal int64
		deadlinePieces := 0
		hedgeCircuitOpenAny := false
		for _, tr := range torr.ListActiveTorrent() {
			if tr.Torrent == nil {
				continue
			}
			hedgeTriggerTotal += tr.Torrent.HedgeTriggerCount()
			deadlinePieces += tr.Torrent.PieceDeadlineCount()
			if tr.Torrent.HedgeCircuitOpen() {
				hedgeCircuitOpenAny = true
			}
		}
		// Peer view split by transport - conn slots are capped, so a transport is only worth
		// the share of useful bytes it returns for the share of slots it takes.
		peerStats := torr.CollectPeerTransportStats()
		// Gradient2 closed-loop state: the dry run reads backing_off/limit_max to see the loop
		// react to queueing before its 32-request ceiling is raised.
		g2Stats := torr.CollectGradient2Stats()

		shortStream, shortFetch := native.ShortReadCounts()
		repairedStream, unfilledStream := native.ShortReadRepairCounts()

		_, _ = fmt.Fprintf(w, `{"version":"%s", "config_source":"%s", "uptime":"%s", "cache_entries":%d, "cache_size_mb":%.2f, "cleanup_hashes":%d, "cleanup_offsets":%d, "cleanup_activities":%d, "locks_total":%d, "master_concurrency_limit":%d, "streaming_threshold_kb":%d, "config_preload_workers":%d, "max_conns_per_host":%d, "read_ahead_total_bytes":%d, "read_ahead_active_bytes":%d, "read_ahead_stale_bytes":%d, "read_ahead_entries":%d, "read_ahead_budget":%d, "read_ahead_percent":%.2f, "read_ahead_active_percent":%.2f, "read_ahead_stale_percent":%.2f, "warmup_duration_buckets_lt_2_5_10_15_30_60_120_gte120s":%s, "hedge_trigger_count":%d, "hedge_circuit_open":%t, "fetch_singleflight_dedup":%d, "peer_eject_count":%d, "v304_banned_peers":%d, "fuse_short_reads":%d, "fuse_short_reads_repaired":%d, "fuse_short_reads_failed":%d, "short_read_stream":%d, "short_read_fetch":%d, "short_read_repaired":%d, "short_read_unfilled":%d, "peer_conns_tcp":%d, "peer_conns_utp":%d, "peer_rated_tcp":%d, "peer_rated_utp":%d, "peer_useful_bps_tcp":%.0f, "peer_useful_bps_utp":%.0f, "peer_eject_count_utp":%d, "peer_churn_count":%d, "peer_churn_count_utp":%d, "deadline_pieces":%d, "gradient2_peers":%d, "gradient2_backing_off":%d, "gradient2_limit_min":%d, "gradient2_limit_max":%d}`,
			AppVersion,
			gc().ConfigPath,
			time.Since(startTime),
			cacheStats.Entries, float64(cacheStats.Size)/(1024*1024),
			cleanupStats.DeletedHashesTotal, cleanupStats.OffsetsTotal, cleanupStats.ActivitiesTotal,
			lockStats.TotalLocks,
			gc().MasterConcurrencyLimit,
			gc().StreamingThreshold/1024,
			gc().PreloadWorkers,
			gc().MaxConnsPerHost,
			raTotal, raActive, raStale, raEntries, raBudget,
			raPercent, raActivePercent, raStalePercent,
			warmupBucketsJSON,
			hedgeTriggerTotal, hedgeCircuitOpenAny, fetchFlightDedupCount.Load(), peerStats.EjectTotal, torr.V304BannedCount(),
			fuseShortReadCount.Load(), fuseShortReadRepaired.Load(), fuseShortReadFailed.Load(), shortStream, shortFetch, repairedStream, unfilledStream,
			peerStats.ConnsTCP, peerStats.ConnsUTP, peerStats.RatedTCP, peerStats.RatedUTP,
			peerStats.UsefulBpsTCP, peerStats.UsefulBpsUTP,
			peerStats.EjectUTP, peerStats.ChurnTotal, peerStats.ChurnUTP, deadlinePieces,
			g2Stats.Peers, g2Stats.BackingOff, g2Stats.LimitMin, g2Stats.LimitMax)
	}

	ctl.Webhook = handlePlexWebhook

	ctl.Profiling = func(w http.ResponseWriter, r *http.Request) {
		totalReads, cacheHits, httpFetches, streamingReads, avgHTTPLatency, avgCacheLatency, cacheHitRate := globalProfilingStats.Stats()

		_, _ = fmt.Fprintf(w, `{"version":"%s", "total_reads":%d, "cache_hits":%d, "cache_hit_rate_pct":%.2f, "http_fetches":%d, "streaming_reads":%d, "non_streaming_reads":%d, "avg_http_latency_ms":%.2f, "avg_cache_latency_ms":%.2f, "max_conns_per_host":%d}`,
			AppVersion,
			totalReads,
			cacheHits,
			cacheHitRate,
			httpFetches,
			streamingReads,
			totalReads-streamingReads,
			float64(avgHTTPLatency.Microseconds())/1000.0,
			float64(avgCacheLatency.Microseconds())/1000.0,
			gc().MaxConnsPerHost)
	}

	ctl.Prometheus = handlePrometheus

	ctl.TTFF = func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"sessions_completed":%d,"sessions_filtered":%d,`+
			`"open_to_header_ms":%s,"open_to_deep_read_ms":%s,"seek_latency_ms":%s,`+
			`"read_latency_ms":{"warmup_head":%s,"warmup_tail":%s,"racache_hit":%s,"fetch_block":%s,"rolling_hit":%s},`+
			`"stalls":{"count":%d,"max_ms":%d}}`,
			ttffStats.sessionsCompleted.Load(), ttffStats.sessionsFiltered.Load(),
			histJSON(&ttffStats.openToHeader), histJSON(&ttffStats.openToDeepRead), histJSON(&ttffStats.seekLatency),
			histJSON(&ttffStats.warmupHead), histJSON(&ttffStats.warmupTail),
			histJSON(&ttffStats.raCacheHit), histJSON(&ttffStats.fetchBlock), histJSON(&ttffStats.rollingHit),
			ttffStats.stallCount.Load(), ttffStats.maxStallMS.Load())
	}

	ctl.Sessions = handleSessions
	ctl.SessionQuality = sessionQualityHandler(source)
	ctl.Dashboard = handleDashboard
	ctl.DashboardArtwork = handleDashboardArtwork
	// Assigned only when the database is open: a nil *metadb.DB in the interface
	// would not compare equal to nil and the handler would never answer 503.
	var healthStore readabilityLister
	if stateDB != nil {
		healthStore = stateDB
	}
	ctl.TorrentsHealth = newTorrentsHealthHandler(healthStore, fileStates.WarmSnapshot, logger)
	ctl.ScrapeTrigger = handleScrapeTrigger
	ctl.ScrapeStatus = handleScrapeStatus
	ctl.Health = newHealthChecks().handler
	ctl.Live = handleLive
	ctl.Startup = app.startup.handler
	ctl.WarmupEvict = newWarmupEvictHandler(evictWarmupTo)

	ctl.Config = handleConfig

	ctl.GostormSettings = gostormSettingsProxy

	ctl.Restart = handleRestart

	episodeNames := &episodeEntries{source: source, log: logger}

	// Library API (external clients)
	// Adds one title without any discovery: register the
	// torrent, wait for its file list, write the stub. It exists so an agent that has
	// no access to the filesystem can still file a title into the library.
	{
		// One token for both the bearer gate and the routes that fail closed without
		// one: read once here, because the middleware enforces the start-up value and a
		// later POST /api/config must not make the two disagree.
		app.controlToken = gc().APIToken
		var registry library.EpisodeRegistry
		var probeStore swarmProbeStore
		if stateDB != nil {
			registry = stateDB
			probeStore = stateDB
		}
		libMgr := library.New(library.Config{
			BeginAdd:       beginSubtitlePassImport,
			FileActions:    newFileActionHooks(newSwarmProbe(nativeClient, probeStore, true)),
			MoviesDir:      filepath.Join(gc().PhysicalSourcePath, "movies"),
			TVDir:          filepath.Join(gc().PhysicalSourcePath, "tv"),
			GoStormURL:     gc().GoStormBaseURL,
			GoStorm:        newLibraryEngineClient(),
			Registry:       registry,
			Replacements:   replacementRecovery,
			WarmPolicies:   policies,
			StoredFiles:    func(hash string) []library.TorrentFile { return storedFileList(hash) },
			StoredRecords:  storedRecordList,
			Linked:         func() map[string]struct{} { return app.linked.current() },
			FileState:      libraryFileFacts,
			ListEvidence:   libraryListEvidence,
			Probe:          newSwarmProbe(nativeClient, probeStore, false),
			Confirm:        confirmPlayByHand,
			TokenSet:       apiTokenSet,
			InvalidatePath: invalidateSyncRemovedPath,
			// Replacement keeps the current registry row at the same path.
			InvalidateReplacedPath: invalidateSyncReplacedPath,
			NotifyEpisodeEntries:   episodeNames.notify,
			// Read-only view of the holes the reaper left, for a client that can decide
			// what to do about them.
			Gaps: func() ([]library.Gap, error) {
				if stateDB == nil {
					return nil, nil
				}
				rows, err := stateDB.EpisodeGaps()
				if err != nil {
					return nil, err
				}
				out := make([]library.Gap, 0, len(rows))
				for _, g := range rows {
					// Same spelling the sync logs use, so a client and the log agree on
					// what the show is called.
					show := library.ShowNameFromEpisodePath(g.FilePath)
					out = append(out, library.Gap{
						EpisodeKey: g.EpisodeKey, Show: show, Season: g.Season,
						ShowIMDB: g.ShowIMDB, Path: g.FilePath,
						DeadHash: g.DeadHash, RemovedAt: g.RemovedAt,
						LastAttempt: g.LastAttempt,
					})
				}
				return out, nil
			},
			// Same record the FUSE unlink handler writes: without it a later
			// add can file the title back.
			Blacklist: func(path, hash string) error {
				if globalTorrentRemover == nil {
					return fmt.Errorf("the torrent remover is not running")
				}
				if len(hash) != 40 {
					return fmt.Errorf("malformed info hash %q", hash)
				}
				return globalTorrentRemover.addToBlacklist(hash, globalTorrentRemover.deriveTitleFromPath(path))
			},
			Logger:       logger,
			OnAdded:      onLibraryAdded,
			MediaServer:  mediaserver.New(gc().Plex.URL, gc().Plex.Token),
			MovieSection: gc().Plex.LibraryID,
			TVSection:    gc().Plex.TVLibraryID,
		})
		if err := libMgr.InitializeWarmPolicies(); err != nil {
			logger.Warn("Cannot count filed cold releases at startup.", "err", err)
		}
		// rm through the mount removes the stub the same way the API does, and drops
		// the torrent only when no other stub uses it.
		unlinkRemove = func(ctx context.Context, path string) error {
			_, err := libMgr.Remove(ctx, library.RemoveRequest{Path: path})
			return err
		}
		// Catch-up (idle unless warm_on_add is on): warms the titles already filed.
		libraryUnlinked.Store(&libraryUnlinkedFn{func() (int, bool) {
			if app.linked.current() == nil { // the set aged out since the last list
				return 0, false
			}
			return libMgr.UnlinkedStubs()
		}})
		startCatchup(libMgr)
		// Next episode (idle unless warm_next_episode is on): see warm_next.go.
		startWarmNext(libMgr)
		libHandler := library.NewHandler(libMgr)
		ctl.LibraryAdd = libHandler.Add
		ctl.LibraryNZB = newNZBHandler(usenetRuntime)
		ctl.LibraryNZBCheck = newNZBCheckHandler(usenetRuntime)
		ctl.LibraryNZBSchedule = usenetRuntime.schedule.handle
		ctl.LibraryNZBLookup = newNZBLookupHandler(usenetRuntime)
		ctl.LibraryNZBStatus = usenetRuntime.handleStatus
		ctl.LibraryRemove = libHandler.Remove
		ctl.LibraryList = libHandler.List
		ctl.LibraryInspect = libHandler.Inspect
		ctl.LibraryProbe = libHandler.Probe
		ctl.LibraryReadiness = readinessHandler(gc().TorrentImportReadiness, app.auth, checkMountedHeader)
		ctl.LibraryAudit = libHandler.Audit
		ctl.LibraryFile = libHandler.File
		ctl.LibraryConfirm = libHandler.Confirm
		ctl.LibraryPolicy = libHandler.Policy
		ctl.FileActionPreview = libHandler.FileAction("")
		ctl.FileRetryWarmup = libHandler.FileAction(library.FileRetryWarmup)
		ctl.FileEvictCache = libHandler.FileAction(library.FileEvictCache)
		ctl.FileRepair = libHandler.FileAction(library.FileRepair)
	}

	// Control server: metrics, dashboard API and the library API.
	// WriteTimeout bounds the slowest handler, POST /api/library/add. Worst
	// case from internal/library: the .torrent upload (30 s, gostorm client
	// timeout) + the engine add (at most 120 s: the add waits for the metadata
	// and saves the record, bounded by the caller's metadata_wait plus 5 s) +
	// the metadata poll (maxMetadataWait 300 s, plus one 30 s poll and one 3 s
	// sleep past the deadline; an add that answered has the metadata, so this
	// is a ceiling, not a typical cost) + the replacement read
	// (replacementReadTimeout 60 s) + a cleanup RemoveTorrent (30 s) = 573 s.
	// 600 s leaves margin. Waiting on another add of the same hash is not
	// counted: that client is cut off, the add itself still completes.
	// ReadTimeout covers the body, capped at 1 MiB (maxBodyBytes): 60 s is
	// about 17 KB/s. No route streams (checked: no Flush loop, SSE or log tail).
	// A failed listen is logged, not fatal: the FUSE mount and the engine do not
	// depend on this port, and the process has always run on without it.
	if gc().APIToken != "" {
		logger.Info("[Control] bearer-token auth enabled")
	}
	routes := apiauth.NewRegistrar()
	registerControlRoutes(routes, ctl)
	controlSrv := &http.Server{
		Addr:              fmt.Sprintf(":%d", gc().MetricsPort),
		Handler:           newControlGate(routes, app.auth, app.jwt, gc()),
		ErrorLog:          redact.ErrorLog(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      600 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	rootData := &VirtualMkvRoot{
		sourcePath:     source,
		subtitleMount:  newConfiguredSubtitleMount(gc(), backgroundStopChan),
		usenet:         usenetRuntime.library,
		usenetReserved: usenetRuntime.enabled,
	}
	defer stopSubtitleMount(rootData.subtitleMount)
	app.subtitlePlanMount.Store(rootData.subtitleMount)
	defer app.subtitlePlanMount.Store(nil)
	app.openSubtitlePass(gc(), rootData.subtitleMount, source, GetStateDir())
	defer app.closeSubtitlePass()

	history := startPlaybackHistory(GetStateDir(), AppVersion, time.Now, atomicfile.WriteFileAt)
	processPlaybackHistory.Store(history)

	go func() {
		if err := controlSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Info(fmt.Sprintf("[Control] server on %s stopped: %v", controlSrv.Addr, err), "addr", controlSrv.Addr, "err", err)
		}
	}()

	// Graceful shutdown: saves the inode map before exit.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	var server *fuse.Server // Declare here to be accessible in goroutine
	var err error           // Declare err here too
	go func() {
		sig := <-sigChan
		logger.Info(fmt.Sprintf("Received signal %v, initiating graceful shutdown...", sig), "sig", sig)
		shutdownStarted.Store(true)
		usenetRuntime.schedule.shutdown()

		code := shutdown(shutdownSteps{
			closeSessions: closeAllSessions,
			saveState: func() {
				if globalInodeMap == nil {
					return
				}
				if globalInodeMap.IsDirty() {
					if err := globalInodeMap.SaveToDisk(); err != nil {
						logger.Info(fmt.Sprintf("InodeMap: Shutdown save FAILED: %v", err), "err", err)
					} else {
						files, dirs, _, _ := GetInodeMapStats()
						logger.Info(fmt.Sprintf("InodeMap: Shutdown save complete (%d files, %d dirs)", files, dirs), "files", files, "dirs", dirs)
					}
				}
				ShutdownGlobalInodeMap()
			},
			// Stop the managers explicitly: os.Exit bypasses defer statements.
			stopBackground: func() {
				// closeAllSessions has flushed the final confirmed plays.
				// Drain under the existing shutdown deadline after saving state.
				history.close()
				stopRolling()
				stopSharedCache()
				backgroundStopOnce.Do(func() { close(backgroundStopChan) })
				usenetRuntime.stopWindowWarmup()
				app.closeSubtitlePass()
				if globalRateLimiter != nil {
					globalRateLimiter.Stop()
				}
				if globalLockManager != nil {
					globalLockManager.Stop()
				}
				if globalCleanupManager != nil {
					globalCleanupManager.Stop()
				}
				stopSubtitleMount(rootData.subtitleMount)
			},
			unmount: func() error {
				if server == nil {
					return nil
				}
				return server.Unmount()
			},
			detach: func() error { return lazyDetach(mount) },
			closeEngine: func() {
				torr.StopEngine()
				stopUsenet()
				closeCacheVolume()
			},
			restartRequired: restartRequested.Load(),
			logf:            flog.Logf(logger),
		}, shutdownDeadline, shutdownDetachAfter)
		logger.Info(fmt.Sprintf("Graceful shutdown finished, exiting with %d", code), "code", code)
		os.Exit(code)
	}()

	if w := fuseTTLWarning(gc()); w != "" {
		logger.Warn(w)
	}
	server, err = fs.Mount(mount, rootData, fuseOptions(gc()))
	if err != nil {
		logger.Error("FUSE mount failed", "err", err)
		history.close()
		stopSharedCache()
		app.closeSubtitlePass()
		stopSubtitleMount(rootData.subtitleMount)
		usenetRuntime.stopWindowWarmup()
		closeCacheVolume()
		stopUsenet()
		os.Exit(1)
	}

	episodeNames.root.Store(&rootData.Inode)
	flog.Printf(logger, fuseMountedFmt, mount)
	app.startup.markMounted(mount)
	if app.auth.Mode() != apiauth.ModeOpen || app.jwt != nil {
		go runDashboardPlex(source, mount, backgroundStopChan)
	}
	startSubtitleMigration(gc(), GetStateDir(), source, mount, rootData.subtitleMount != nil, backgroundStopChan, logger)
	go observeMountBDI(mount)

	go ttffCleanupLoop()

	server.Wait()
	episodeNames.root.Store(nil)
	if deferToShutdown() {
		select {} // the shutdown goroutine exits with the right code by its deadline
	}
	history.closeAfterUnmount()
}

// Opening the checkpoint never starts work. A missing cache or an unreadable
// checkpoint disables maintenance without keeping the filesystem from mounting.
func (a *App) openSubtitlePass(cfg *config.Config, mount *subtitleMount, source, dir string) {
	if !cfg.SubtitlePlanMaintenance {
		return
	}
	if mount == nil || mount.disk == nil || source == "" || dir == "" {
		logger.Warn("[Subtitles] Maintenance requires a source, state and persistent plans")
		return
	}
	pass, err := newSubtitlePass(mount, source, dir)
	if err != nil {
		logger.Warn("[Subtitles] Maintenance checkpoint unavailable")
		return
	}
	socket, err := startSubtitlePassSocket(dir, pass)
	if err != nil {
		if err := pass.Close(); err != nil {
			logger.Warn("[Subtitles] Could not close maintenance checkpoint")
		}
		logger.Warn("[Subtitles] Local maintenance socket unavailable")
		return
	}
	pass.socket = socket
	a.subtitlePass.Store(pass)
}

func (a *App) closeSubtitlePass() {
	if pass := a.subtitlePass.Load(); pass != nil {
		err := pass.Close()
		if a.subtitlePass.CompareAndSwap(pass, nil) && err != nil {
			logger.Warn("[Subtitles] Could not close local maintenance")
		}
	}
}

// newConfiguredSubtitleMount snapshots the subtitle switches for this FUSE mount.
func newConfiguredSubtitleMount(cfg *config.Config, stop <-chan struct{}) *subtitleMount {
	mount := newSubtitleMount(cfg.HideEmbeddedSubtitles, stop)
	if mount == nil || !cfg.PersistSubtitlePlans {
		return mount
	}
	if cfg.WarmupDir == "" {
		logger.Warn("[Subtitles] Persistent plan cache disabled because warmup_dir is unset")
		return mount
	}
	var guard *warmup.AllocationGuard
	if app != nil {
		guard = app.cacheVolume
	}
	if cfg.CacheVolumeQuotaGiB == 0 || guard != nil {
		mount.disk = openSubtitlePlanDisk(mount.ctx, cfg.WarmupDir, subtitlePlanDiskQuota, guard)
	}
	if mount.disk == nil {
		logger.Warn("[Subtitles] Persistent plan cache disabled because warmup_dir is unavailable")
	} else {
		mount.warmOnAdd = cfg.PrepareSubtitlePlansOnAdd
		logger.Info("[Subtitles] Persistent plan cache enabled")
	}
	return mount
}

func stopSubtitleMount(mount *subtitleMount) {
	if mount != nil {
		mount.cancel()
		ctx, cancel := context.WithTimeout(context.Background(), subtitlePlanDiskStopLimit)
		defer cancel()
		mount.disk.wait(ctx)
	}
}

func startHandleGC() {
	ticker := time.NewTicker(15 * time.Minute)
	safeGo(func() {
		for range ticker.C {
			count := 0
			app.activeHandles.Range(func(key, value interface{}) bool {
				h := key.(*MkvHandle)
				h.mu.Lock()
				idle := time.Since(h.lastActivityTime)
				path := h.path
				h.mu.Unlock()

				if idle > 1*time.Hour {
					logger.Info(fmt.Sprintf("[V239] Force closing orphan handle (idle 1h): %s", path), "path", path)
					// Drop the handle's resources without spending the kernel Release's
					// latch: the handle may read again, and the real Release must still run.
					h.sweepOrphan()
					count++
				}
				return true
			})
			if count > 0 {
				logger.Info(fmt.Sprintf("[V239] Handle GC: cleaned %d orphan handles", count), "count", count)
			}
		}
	})
}

// GetStateDir returns the centralized state directory path.
func GetStateDir() string {
	if gc().RootPath == "" {
		return "/home/pi/STATE"
	}
	return filepath.Join(gc().RootPath, "STATE")
}
