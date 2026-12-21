package settings

import (
	"encoding/json"
	"io"
	"io/fs"

	"path/filepath"
	"strings"
	"sync"

	"flodni/internal/gostorm/log"
)

type BTSets struct {
	// Cache
	CacheSize       int64 // in byte, def 128 MB
	ReaderReadAHead int   // in percent, 5%-100%, [...S__X__E...] [S-E] not clean
	PreloadCache    int   // in percent

	// Disk
	UseDisk           bool
	TorrentsSavePath  string
	RemoveCacheOnDrop bool

	// Torrent
	ForceEncrypt             bool
	RetrackersMode           int  // 0 - don`t add, 1 - add retrackers (def), 2 - remove retrackers 3 - replace retrackers
	TorrentDisconnectTimeout int  // in seconds
	EnableDebug              bool // debug logs

	// BT Config
	EnableIPv6        bool
	DisableTCP        bool
	DisableUTP        bool
	DisableUPNP       bool
	DisableDHT        bool
	DisablePEX        bool
	DisableUpload     bool
	DownloadRateLimit int // in kb, 0 - inf
	UploadRateLimit   int // in kb, 0 - inf
	ConnectionsLimit  int
	// AggressivePeerManagement enables warmup-phase PEX churn and tail-hedging for
	// streaming cold-start latency. Defaults to true (see SetDefaultConfig/loadBTSets) —
	// validated in production since 2026-07-03: circuit breaker threshold confirmed
	// against real trip data, no panics/regressions observed.
	AggressivePeerManagement bool
	PeersListenPort          int
	BlockListURL             string

	// HTTPS
	SslPort int
	SslCert string
	SslKey  string

	// Reader
	ResponsiveMode bool // enable Responsive reader (don't wait pieceComplete)
	AdaptiveShield bool // enable auto-STRICT on corruption (V303); default false

	// FS
	ShowFSActiveTorr bool

	// Storage preferences
	StoreSettingsInJson bool
}

func (v *BTSets) String() string {
	buf, _ := json.Marshal(v)
	return string(buf)
}

var (
	BTsets   *BTSets
	btsetsMu sync.RWMutex
)

// Normalize clamps sets to the values the engine accepts, the same way SetBTSets does
// before it stores them. It is pure: a caller that compares a request with the stored
// settings normalizes the request first, or a defaulted field reads as a change.
func Normalize(sets *BTSets) {
	// V301: Failsafe checks - only set defaults if the value is truly missing/invalid (<= 0)
	if sets.CacheSize <= 0 {
		sets.CacheSize = 128 * 1024 * 1024
	}
	if sets.ConnectionsLimit <= 0 {
		sets.ConnectionsLimit = 25
	}
	if sets.TorrentDisconnectTimeout <= 0 {
		sets.TorrentDisconnectTimeout = 30
	}

	if sets.ReaderReadAHead < 5 {
		sets.ReaderReadAHead = 5
	}
	if sets.ReaderReadAHead > 100 {
		sets.ReaderReadAHead = 100
	}

	if sets.PreloadCache < 0 {
		sets.PreloadCache = 0
	}
	if sets.PreloadCache > 100 {
		sets.PreloadCache = 100
	}
}

func SetBTSets(sets *BTSets) {
	_ = setBTSets(sets, false)
}

// TrySetBTSets publishes a fresh settings copy only after it commits.
// The legacy SetBTSets still applies the in-memory change on write failure.
func TrySetBTSets(sets *BTSets) error {
	return setBTSets(sets, true)
}

func setBTSets(sets *BTSets, requireCommit bool) error {
	btsetsMu.Lock()
	defer btsetsMu.Unlock()

	if ReadOnly || tdb == nil {
		return ErrStoreUnavailable
	}
	Normalize(sets)
	if sets.TorrentsSavePath == "" {
		sets.UseDisk = false
	}
	buf, err := json.Marshal(sets)
	if err != nil {
		log.TLogln("Error marshal btsets", err)
		return err
	}
	err = trySetOn(tdb, "Settings", "BitTorr", buf)
	if err != nil && requireCommit {
		return err
	}
	BTsets = sets
	if sets.UseDisk {
		go func(s *BTSets) {
			rootPath := filepath.Clean(s.TorrentsSavePath)
			err := filepath.WalkDir(rootPath, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() && strings.ToLower(d.Name()) == ".tsc" {
					btsetsMu.Lock()
					s.TorrentsSavePath = path
					btsetsMu.Unlock()
					log.TLogln("Find directory \"" + s.TorrentsSavePath + "\", use as cache dir")
					return io.EOF
				}
				// Limit depth: if we are more than 1 level deep from rootPath, skip
				if d.IsDir() {
					rel, err := filepath.Rel(rootPath, path)
					if err == nil && strings.Count(rel, string(filepath.Separator)) > 0 {
						return filepath.SkipDir
					}
				}
				if d.IsDir() && strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			})
			// io.EOF is the "found it" signal returned above.
			if err != nil && err != io.EOF {
				log.TLogln("Error scan for .tsc directory:", err)
			}
		}(sets)
	}
	return err
}

// DefaultBTSets is what "reset to defaults" stores.
func DefaultBTSets() *BTSets {
	sets := new(BTSets)
	sets.CacheSize = 128 * 1024 * 1024 // 128 MB
	sets.PreloadCache = 0
	sets.ConnectionsLimit = 25
	sets.RetrackersMode = 1
	sets.TorrentDisconnectTimeout = 15
	sets.ReaderReadAHead = 75 // 75%
	sets.EnableIPv6 = true
	sets.ResponsiveMode = true
	sets.AdaptiveShield = true
	sets.DisableUTP = true
	sets.ShowFSActiveTorr = true
	sets.StoreSettingsInJson = true
	sets.AggressivePeerManagement = true
	return sets
}

func SetDefaultConfig() {
	btsetsMu.Lock()
	defer btsetsMu.Unlock()

	sets := DefaultBTSets()
	BTsets = sets
	if !ReadOnly {
		buf, err := json.Marshal(BTsets)
		if err != nil {
			log.TLogln("Error marshal btsets", err)
			return
		}
		tdb.Set("Settings", "BitTorr", buf)
	}
}

// Snapshot returns a copy of the stored settings (the zero value before they load).
func Snapshot() BTSets {
	btsetsMu.RLock()
	defer btsetsMu.RUnlock()
	if BTsets == nil {
		return BTSets{}
	}
	return *BTsets
}

// GetResponsiveMode returns the current ResponsiveMode setting with mutex protection.
func GetResponsiveMode() bool {
	btsetsMu.RLock()
	defer btsetsMu.RUnlock()
	// Readable before settings are loaded; a nil deref here would crash the read
	// path during startup rather than fall back to the default.
	if BTsets == nil {
		return false
	}
	return BTsets.ResponsiveMode
}

// GetAdaptiveShield returns the current AdaptiveShield setting with mutex protection.
func GetAdaptiveShield() bool {
	btsetsMu.RLock()
	defer btsetsMu.RUnlock()
	if BTsets == nil {
		return false
	}
	return BTsets.AdaptiveShield
}

func loadBTSets() {
	btsetsMu.Lock()
	defer btsetsMu.Unlock()

	buf := tdb.Get("Settings", "BitTorr")
	if len(buf) > 0 {
		err := json.Unmarshal(buf, &BTsets)
		if err == nil {
			// The same clamps a save applies: an unnormalized legacy or hand-edited store
			// would otherwise make the first save a CLIENT diff made of defaults alone.
			Normalize(BTsets)
			return
		}
		log.TLogln("Error unmarshal btsets", err)
	}
	// initialize defaults only on error
	sets := new(BTSets)
	sets.CacheSize = 128 * 1024 * 1024 // 128 MB
	sets.PreloadCache = 0
	sets.ConnectionsLimit = 25
	sets.RetrackersMode = 1
	sets.TorrentDisconnectTimeout = 15
	sets.ReaderReadAHead = 75 // 75%
	sets.EnableIPv6 = true
	sets.ResponsiveMode = true
	sets.AdaptiveShield = true
	sets.DisableUTP = true
	sets.ShowFSActiveTorr = true
	sets.StoreSettingsInJson = true
	sets.AggressivePeerManagement = true
	BTsets = sets
	if !ReadOnly {
		buf, err := json.Marshal(BTsets)
		if err != nil {
			log.TLogln("Error marshal btsets", err)
			return
		}
		tdb.Set("Settings", "BitTorr", buf)
	}
}
