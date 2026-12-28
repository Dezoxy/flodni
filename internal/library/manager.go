package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flodni/internal/flog"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"flodni/internal/atomicfile"
	"flodni/internal/metadb"
	"flodni/internal/vfs"
)

const (
	defaultMetadataWait = 60
	maxMetadataWait     = 300
)

// replacementReadBytes is how much of a replacing release's first file must arrive
// before the stubs it replaces may go. 64 KiB is a few pieces: enough to show the
// swarm delivers, small enough to cost seconds on a live one.
const replacementReadBytes = 64 << 10

// replacementSampleSize is how many files of a replacing pack the check reads: the
// one being replaced, the first and the last episode by name, never more. A bound
// on cost, not a proof: a dead file outside the sample can still pass.
const replacementSampleSize = 3

// replacementReadTimeout bounds that read, for the whole sample together. A release with no seeds would otherwise
// hold the request open until the client gives up; a minute matches the metadata
// wait. A variable so tests can shrink it.
var replacementReadTimeout = 60 * time.Second

var reInfoHash = regexp.MustCompile(`^[a-f0-9]{40}$|^[a-z2-7]{32}$`)

// reDate is the one date shape a request may carry: a year or a full date, ASCII digits
// only. Its year ends up in a folder or file name.
var reDate = regexp.MustCompile(`^\d{4}(-\d{2}-\d{2})?$`)

// EpisodeRegistry is the subset of the state DB the manager writes to. A TV stub that
// is not registered is deleted by the next TV sync as orphaned, so this is required for
// TV adds.
type EpisodeRegistry interface {
	UpsertEpisode(key string, entry metadb.EpisodeEntry) error
	GetEpisode(key string) (*metadb.EpisodeEntry, bool, error)
	DeleteEpisode(key string) error
	DeleteEpisodesByFilePath(path string) error
	EpisodesByFilePath(path string) ([]metadb.EpisodeEntry, error)
}

// Config wires the manager to the on-disk layout and the engine.
type Config struct {
	FileActions  FileActionHooks
	MoviesDir    string
	TVDir        string
	GoStormURL   string
	GoStorm      GoStorm
	Registry     EpisodeRegistry
	Replacements *ReplacementRecovery
	WarmPolicies *WarmPolicies
	// InvalidatePath, when set, drops the FUSE layer's cached state for a removed stub.
	InvalidatePath func(string)
	// InvalidateReplacedPath evicts cached state and sessions after an
	// in-place change or rollback. The manager handles registry changes.
	InvalidateReplacedPath func(string)
	// NotifyEpisodeEntries refreshes published TV names, including rolled-back
	// writes. Add calls it after releasing its locks, never from a FUSE removal.
	NotifyEpisodeEntries func([]string)
	// Blacklist, when set, records a removed release the way the FUSE unlink handler
	// does, so the title is not filed back by mistake. Called only when the caller asks.
	Blacklist func(path, hash string) error
	// Gaps, when set, reports the episodes the reaper removed and has not been able to
	// replace. Read-only: what to do about a hole is a decision for the client, which
	// can ask the user; the engine only says which ones are open.
	Gaps func() ([]Gap, error)
	// StoredFiles, when set, is the file list saved with a torrent's record (engine
	// ids), read without waking the torrent; nil when there is none. GET
	// /api/library/audit needs it.
	StoredFiles func(hash string) []TorrentFile
	// StoredRecords, when set, lists the torrent records the engine stores (hash in
	// lower-case hex and the stored name). GET /api/library/audit reports the ones no
	// stub references as orphan_records.
	StoredRecords func() []StoredRecord
	// Linked, when set, is the daemon's set of stub base names some library symlink
	// points at, nil while there is no usable set (no walk yet, no root, too old). It
	// feeds the linked field of the list. It must be cheap and must not touch the disk.
	Linked func() map[string]struct{}
	// FileState, when set, reports the daemon's per-file facts (warm record, played and
	// eviction marks, an open session) for GET /api/library/file; nil reads as none.
	FileState func(hash string, fileIndex int) FileFacts
	// ListEvidence supplies bounded, memory-only observations for HTTP listings.
	// Unlike FileState it must never inspect playback sessions.
	ListEvidence func(hash string, fileIndex int, size int64) ListEvidence
	// Probe checks a filed torrent directly, without opening the virtual file.
	Probe func(context.Context, Item) ProbeResult
	// Confirm, when set, records a play of the file the way a play webhook does for the
	// file it resolves to (POST /api/library/confirm). TokenSet says whether the control
	// port has an api_token; the route answers 403 unless it does.
	Confirm  func(hash string, fileIndex int)
	TokenSet func() bool
	Logger   *slog.Logger
	// MediaServer, when set, is asked to rescan the section a stub was added to or
	// removed from. MovieSection and TVSection are its library ids.
	MediaServer  MediaServer
	MovieSection int
	TVSection    int
	// RefreshDelay is how long refreshes are coalesced for; 0 means the default.
	RefreshDelay time.Duration
	// BeginAdd brackets a validated, non-dry-run import and returns its cleanup.
	BeginAdd func() func()
	// OnAdded, when set, is called once after an add that wrote stubs, not for a
	// title that was already present and not for a failure. Each file carries the
	// engine's file id. It runs under the hash locks, so it must only enqueue:
	// memory only, never blocking.
	OnAdded func(hash string, files []AddedFile)
}

// Manager adds and removes library entries on behalf of external clients: it does what
// the catalogue sync used to do for one title, without any of the discovery.
type Manager struct {
	fileActionMu sync.Mutex
	cfg          Config

	mu        sync.Mutex
	hashLocks *keyLocks // one lock per info hash
	showLocks *keyLocks // one per show: exclusive for packs, shared for single episodes
	// A replacement can delete a stub of another hash while it holds its own hash
	// and show locks. Its removal lock protects that deletion against snapshots and
	// removals of the replaced hash without nesting two hash locks.
	removalLocks *keyLocks

	// Protected by mu. A writer cancels the probe for its stub before changing it.
	probes  map[string]*activeProbe
	writers map[string]int

	// unlinked is the count of stubs with linked=false in the last list of each kind
	// (movies, tv); nil until listed, or when that list had no linked set.
	unlinked [2]atomic.Pointer[int]

	refreshPending map[int]bool
	refreshDirty   map[int]bool
}

func New(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = flog.New(os.Stdout, "", true)
	}
	cfg.GoStormURL = strings.TrimRight(cfg.GoStormURL, "/")
	return &Manager{cfg: cfg, hashLocks: newKeyLocks(), showLocks: newKeyLocks(), removalLocks: newKeyLocks()}
}

// Error carries the HTTP status the handler should answer with.
type Error struct {
	Status  int
	Message string
	// Err is an optional sentinel a caller can route on with errors.Is, while
	// Status stays what a client is told.
	Err error
}

func (e *Error) Error() string { return e.Message }

// Unwrap lets one value carry both an HTTP status and a sentinel, so a caller
// can route on errors.Is while a client still gets a status.
func (e *Error) Unwrap() error { return e.Err }

// metadataWait is the caller's metadata_wait in seconds, defaulted and capped.
func metadataWait(requested int) int {
	if requested <= 0 {
		return defaultMetadataWait
	}
	return min(requested, maxMetadataWait)
}

// addFailure is the answer to an engine add that failed: no metadata in time is the same
// 504 a metadata poll gives, anything else a rejection.
func addFailure(wait int, err error) *Error {
	if errors.Is(err, errNoMetadata) {
		return errf(http.StatusGatewayTimeout, "no metadata after %ds: %v", wait, err)
	}
	return errf(http.StatusBadGateway, "gostorm rejected the torrent: %v", err)
}

func errf(status int, format string, args ...interface{}) *Error {
	return &Error{Status: status, Message: fmt.Sprintf(format, args...)}
}

// AddRequest describes one title to file into the library. Either Hash or Magnet is
// required; everything else shapes the filename and the stub.
type AddRequest struct {
	Type         string `json:"type"` // "movie" (default) or "tv"
	Hash         string `json:"hash"`
	Magnet       string `json:"magnet"`
	Title        string `json:"title"`
	ReleaseTitle string `json:"release_title"`
	ReleaseDate  string `json:"release_date"`
	Year         int    `json:"year"`
	// IMDB is written into a movie stub. Episode stubs carry none: see addEpisodes.
	IMDB string `json:"imdb"`
	// Is4K overrides the resolution read out of ReleaseTitle.
	Is4K         *bool  `json:"is_4k"`
	Season       int    `json:"season"`
	Episode      int    `json:"episode"` // 0 with Season set means "season pack"
	FirstAirDate string `json:"first_air_date"`
	// EpisodeNumbering opts a TV pack into EP<number> labels scoped to Season.
	EpisodeNumbering string `json:"episode_numbering"`
	// WarmPolicy chooses a new release's policy. Omission inherits any override.
	WarmPolicy string `json:"warm_policy"`
	// FileIndex picks one file inside the torrent; 0 means the largest video file.
	FileIndex int `json:"file_index"`
	// TorrentFile is the release's .torrent (base64 in JSON), when the caller fetched
	// one: the engine gets the metadata at once and keeps the file's own trackers.
	TorrentFile []byte `json:"torrent_file,omitempty"`
	// QualityScore is stored in the TV registry. Left at 0, the next TV sync is free
	// to replace the episode with any release it scores above zero.
	QualityScore int `json:"quality_score"`
	// Replace says what to do when the registry already holds a different release
	// of the same episode: "never", "if-better" (only when QualityScore is greater
	// than the stored one; 0 is never better) or "always". Omitted means "always",
	// which is what an add did before the field existed. A movie never replaces.
	Replace string `json:"replace"`
	// DryRun answers what an add would decide from the registry and the stubs on disk,
	// and does nothing else: no engine call (the torrent is never added, no metadata
	// wait, no read), nothing written, no OnAdded, no scan. A single episode or a movie
	// only: a pack's episodes are known only from the torrent's file list.
	DryRun       bool `json:"dry_run"`
	MetadataWait int  `json:"metadata_wait"`
	// AcceptFiles vets the torrent's file list once metadata arrives; an error drops
	// the torrent and becomes a 422. Not part of the HTTP contract.
	AcceptFiles func(paths []string) error `json:"-"`
}

// AddedFile is one stub written to disk.
type AddedFile struct {
	Path string `json:"path"`
	// FusePath is empty, and so omitted, in a dry run: nothing was written, and callers
	// link every entry that has one.
	FusePath  string `json:"fuse_path,omitempty"`
	Size      int64  `json:"size"`
	FileIndex int    `json:"file_index"`
	Season    int    `json:"season,omitempty"`
	Episode   int    `json:"episode,omitempty"`
}

// Replace policies and add decisions (ADR 3).
const (
	ReplaceNever    = "never"
	ReplaceIfBetter = "if-better"
	ReplaceAlways   = "always"

	DecisionAdded          = "added"
	DecisionAlreadyPresent = "already_present"
	DecisionReplaced       = "replaced"
	DecisionKept           = "kept"

	// ReadabilityUnchecked is what a dry run reports: it never asks the swarm.
	ReadabilityUnchecked = "unchecked"
)

// ReplacedFile is a stub an add replaced: its path, the release it linked to and the
// file index in that release.
type ReplacedFile struct {
	Path      string `json:"path"`
	Hash      string `json:"hash"`
	FileIndex int    `json:"file_index"`
}

// SkippedFile is an episode the replace policy refused. It was not written, so it is
// never in Files.
type SkippedFile struct {
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	Reason  string `json:"reason"`
}

// AddResponse is the answer to an add. Files lists the allowed stubs, including
// intact stubs when an opt-in pack is retried. Callers link each entry that
// carries a fuse_path. A request opts into Decision, Replaced and Skipped with
// the replace or dry_run field.
type AddResponse struct {
	Hash           string         `json:"hash"`
	Title          string         `json:"title"`
	Type           string         `json:"type"`
	Files          []AddedFile    `json:"files"`
	AlreadyPresent bool           `json:"already_present"`
	Decision       string         `json:"decision,omitempty"`
	Replaced       []ReplacedFile `json:"replaced,omitempty"`
	Skipped        []SkippedFile  `json:"skipped,omitempty"`
	WarmPolicy     string         `json:"warm_policy,omitempty"`
	// DryRun and Readability are set only by a dry run: nothing was written or asked.
	DryRun      bool   `json:"dry_run,omitempty"`
	Readability string `json:"readability,omitempty"`
}

// addResult is what filing the episodes of one torrent produced.
type addResult struct {
	files     []AddedFile // all allowed stubs, including intact stubs on retry
	written   []AddedFile // newly written stubs only
	unchanged bool
	replaced  []ReplacedFile
	skipped   []SkippedFile
}

type RemoveRequest struct {
	// Type is "movie" or "tv", or omitted: video requests predate it.
	Type string `json:"type"`
	Path string `json:"path"`
	Hash string `json:"hash"`
	// Blacklist keeps the release out: without it a later add is free to file the
	// title back, which is what you want when removing to upgrade
	// and not what you want when removing for good.
	Blacklist bool `json:"blacklist"`
}

// Gap is an episode removed because its release died and nothing live replaced it.
type Gap struct {
	EpisodeKey string `json:"episode_key"`
	Show       string `json:"show"`
	Season     int    `json:"season"`
	ShowIMDB   string `json:"show_imdb,omitempty"`
	Path       string `json:"path"`
	DeadHash   string `json:"dead_hash"`
	RemovedAt  int64  `json:"removed_at"`
	// LastAttempt is when the engine last re-searched this hole, zero when it never
	// has. No omitempty: the client needs to tell "never tried" from "tried at 0".
	LastAttempt int64 `json:"last_attempt"`
}

// maxGaps caps one listing: the client pages through nothing, it acts on what it
// sees, and an unbounded backlog should not become an unbounded response.
const maxGaps = 500

// ListGaps returns the open holes, oldest first, along with how many there are in
// total: the response is capped, and a client cannot tell a full page from a
// truncated one by its length alone.
func (m *Manager) ListGaps() ([]Gap, int, error) {
	if m.cfg.Gaps == nil {
		return []Gap{}, 0, nil
	}
	gaps, err := m.cfg.Gaps()
	if err != nil {
		// The driver error names the database file: it is logged, not returned, since
		// this endpoint carries no authentication.
		m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: cannot read the episode gaps: %v", err), "err", err)
		return nil, 0, errf(http.StatusInternalServerError, "cannot read the episode gaps")
	}
	if gaps == nil {
		gaps = []Gap{}
	}
	total := len(gaps)
	if len(gaps) > maxGaps {
		gaps = gaps[:maxGaps]
	}
	return gaps, total, nil
}

type RemoveResponse struct {
	Removed []string `json:"removed"`
	// Warnings reports a failed blacklist or warm policy cleanup after removal.
	Warnings []string `json:"warnings,omitempty"`
}

// ListEvidence keeps index coverage separate from a past read observation.
// Missing fields mean unknown, including records from older Core versions.
type ListEvidence struct {
	Windows     string `json:"windows,omitempty"`
	Readability string `json:"readability,omitempty"`
	ReadAge     string `json:"read_age,omitempty"`
}

// Item is one stub as reported by List.
type Item struct {
	Path       string `json:"path"`
	FusePath   string `json:"fuse_path"`
	Size       int64  `json:"size"`
	Hash       string `json:"hash"`
	IMDB       string `json:"imdb,omitempty"`
	FileIndex  int    `json:"file_index"`
	Season     int    `json:"season,omitempty"`
	Episode    int    `json:"episode,omitempty"`
	WarmPolicy string `json:"warm_policy"`
	// ModTime is the stub's mtime, which orders the catch-up feeder (newest first). It
	// is not part of the API answer.
	ModTime time.Time `json:"-"`
	// Linked is true when a library symlink points at this stub's base name, false when
	// none does, and null (nil) when there is no linked set to say.
	Linked *bool `json:"linked"`
	*ListEvidence
}

// StoredRecord is a torrent record the engine stores: its hash (lower-case hex) and
// stored name. Nothing else of the record is carried.
type StoredRecord struct {
	Hash string `json:"hash"`
	Name string `json:"name"`
}

var (
	reStubHash  = regexp.MustCompile(`link=([a-fA-F0-9]{40})`)
	reStubIndex = regexp.MustCompile(`index=(\d+)`)
	reStubIMDB  = regexp.MustCompile(`tt\d{7,10}`)
)

// cleanupCtx is what the rollback paths use: the request context may already be
// cancelled (the client hung up during the metadata wait) and the cleanup still has to
// reach the engine, or the torrent stays hydrated with no stub pointing at it.
func cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// dropTorrent reports whether the engine removed the torrent.
func (m *Manager) dropTorrent(ctx context.Context, hash string) bool {
	if m.cfg.Replacements.Paused() {
		return false
	}
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	removeErr := m.cfg.GoStorm.RemoveTorrent(cctx, hash)
	if removeErr != nil {
		m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: cannot remove torrent %s: %v", hash, removeErr), "hash", hash, "remove_err", removeErr)
	}
	// The failure counter outlives the torrent otherwise: the same release added again
	// later would arrive already condemned, and the reaper would drop it on sight.
	if cf, ok := m.cfg.Registry.(interface{ ClearMetadataFailure(string) error }); ok {
		if err := cf.ClearMetadataFailure(hash); err != nil {
			m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: cannot clear the failure counter for %s: %v", hash, err), "hash", hash, "err", err)
		}
	}
	return removeErr == nil
}

// Add registers the torrent with GoStorm, waits for its file list, and writes the stub
// files the FUSE layer serves. On any failure after the torrent was added it is removed
// again, so a failed call leaves nothing hydrated.
func (m *Manager) Add(ctx context.Context, req AddRequest) (*AddResponse, error) {
	// A request that names none of the lifecycle fields gets the v0.1.0 body.
	optedIn := strings.TrimSpace(req.Replace) != "" || req.DryRun
	var changed []string
	resp, err := m.add(ctx, req, func(path string) {
		if m.cfg.NotifyEpisodeEntries != nil {
			changed = append(changed, path)
		}
	})
	// Kernel invalidation can wait for FUSE. All add, probe and removal
	// locks must be released first, including on partial failures.
	if len(changed) != 0 {
		m.cfg.NotifyEpisodeEntries(changed)
	}
	if resp != nil && !optedIn {
		resp.Decision, resp.Replaced, resp.Skipped = "", nil, nil
	}
	return resp, err
}

func (m *Manager) add(ctx context.Context, req AddRequest, changed func(string)) (*AddResponse, error) {
	if !req.DryRun && m.cfg.Replacements.Paused() {
		return nil, replacementPaused()
	}
	if err := ctx.Err(); err != nil {
		return nil, errf(http.StatusRequestTimeout, "request cancelled: %v", err)
	}
	kind, hash, err := m.validate(&req)
	if err != nil {
		return nil, err
	}
	if !req.DryRun && m.cfg.BeginAdd != nil {
		if end := m.cfg.BeginAdd(); end != nil {
			defer end()
		}
	}

	// Registered first so it runs after the unlocks below: dropping a torrent takes its
	// own hash lock, and nesting that inside the one this add holds is how two adds
	// replacing each other's episodes would deadlock. Every drop is reference-checked -
	// an earlier add of the same hash may still have stubs streaming from it.
	dropped := map[string]bool{}
	defer func() {
		// The engine keys torrents by hex; a base32 request spelling would match nothing.
		for h, replaced := range dropped {
			m.cleanupUnusedTorrent(ctx, canonicalHashKey(h), replaced)
		}
	}()

	// Two clients asking for the same release at once would otherwise both pay the
	// metadata wait and write two stubs; the second one waits here and finds the
	// title already present.
	unlock := m.lockHash(hash)
	defer unlock()
	policies := m.cfg.WarmPolicies
	warmPolicy := policies.policy(hash)
	if req.WarmPolicy != "" && req.WarmPolicy != warmPolicy {
		existing, err := m.filedRelease(hash)
		if err != nil {
			return nil, err
		}
		if len(existing) > 0 || warmPolicy == WarmCold {
			return nil, errf(http.StatusConflict, "the release uses warm_policy %s; change it with POST /api/library/policy", warmPolicy)
		}
		warmPolicy = req.WarmPolicy
	}
	// Legacy adds carry no normal policy field unless the caller asked to use the
	// new controls. An omitted policy still reports an inherited cold override.
	responsePolicy := warmPolicy
	if warmPolicy == WarmNormal && req.WarmPolicy == "" && req.EpisodeNumbering == "" {
		responsePolicy = ""
	}

	// Two releases of the same episode arriving at once carry different hashes, so the
	// lock above does not cover them: they would both write and race on the registry
	// key, leaving the loser's stub unregistered and its torrent running.
	// Two releases of the same episode carry different hashes, so the lock above does
	// not cover them: they would both write and race on the registry key. A pack takes
	// the show exclusively, because it writes episodes for seasons it discovers in the
	// file names and the requested season does not bound them; a single episode only
	// shares the show and locks its own key, so filing a season episode by episode
	// still runs in parallel.
	if kind == "tv" {
		show := "show:" + EpisodeKey(req.Title, 0, 0)
		if req.Episode > 0 {
			defer m.showLocks.RLock(show)()
			// The legacy row may be written too (see episodeKey), so its lock is taken
			// as well, always in key order.
			keys := []string{EpisodeKey(req.Title, req.Season, req.Episode)}
			if legacy := legacyEpisodeKey(req.Title, req.Season, req.Episode); legacy != keys[0] {
				keys = append(keys, legacy)
				sort.Strings(keys)
			}
			for _, k := range keys {
				defer m.hashLocks.Lock("ep:" + k)()
			}
		} else {
			defer m.showLocks.Lock(show)()
		}
	}

	// The stub already on disk is the cheap answer: it saves the metadata wait, and
	// re-adding would duplicate the title under a second name. For TV only an exact
	// episode counts, because one multi-season pack is a single hash behind several
	// seasons: matching by hash alone would report season 2 as already filed.
	if existing, err := m.alreadyPresent(kind, hash, req); err != nil {
		return nil, err
	} else if len(existing) > 0 {
		resp := &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: existing, AlreadyPresent: true, WarmPolicy: responsePolicy,
			Decision: DecisionAlreadyPresent}
		if req.DryRun {
			resp.DryRun, resp.Readability = true, ReadabilityUnchecked
			for i := range resp.Files {
				resp.Files[i].FusePath = ""
			}
		}
		return resp, nil
	}

	if req.DryRun {
		resp, err := m.dryRun(req, kind, hash)
		if resp != nil {
			resp.WarmPolicy = responsePolicy
		}
		return resp, err
	}

	// A single episode is decided here, under its lock and before the engine is
	// contacted: a refused add costs no metadata wait and touches no swarm (a private
	// torrent is not announced). A pack's episodes are only known after metadata, so a
	// pack fetches it once before its verdicts, even when every episode is then refused.
	if kind == "tv" && req.Episode > 0 {
		key, err := m.episodeKey(req.Title, req.Season, req.Episode)
		if err != nil {
			return nil, errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v",
				EpisodeKey(req.Title, req.Season, req.Episode), err)
		}
		v, err := m.replaceVerdict(req.Replace, key, m.singleEpisodePath(req, hash), hash, req.QualityScore)
		if err != nil {
			return nil, err
		}
		if v.refused {
			m.cfg.Logger.Info(fmt.Sprintf("[LibraryAPI] Kept %s S%02dE%02d: %s", req.Title, req.Season, req.Episode, v.reason), "title", req.Title, "season", req.Season, "episode", req.Episode, "reason", v.reason)
			return &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: []AddedFile{}, Decision: DecisionKept, WarmPolicy: responsePolicy,
				Skipped: []SkippedFile{{Season: req.Season, Episode: req.Episode, Reason: v.reason}}}, nil
		}
	}

	file, err := releaseFile(req.TorrentFile, hash)
	if err != nil {
		return nil, err
	}
	magnet := req.Magnet
	if magnet == "" {
		magnet = releaseMagnet(hash, req.Title, file)
	}

	if err := m.uploadReleaseFile(ctx, file, req.Title); err != nil {
		return nil, err
	}
	wait := metadataWait(req.MetadataWait)
	addedHash, err := m.cfg.GoStorm.AddTorrent(withAddWait(ctx, wait), magnet, req.Title)
	if err != nil || addedHash == "" {
		// An interrupted request may still have been taken, and the engine saves it;
		// dropTorrentIfUnused spares a torrent another stub already uses.
		dropped[hash] = false
		return nil, addFailure(wait, err)
	}
	// The filename builders slice the hash, so a malformed answer must stop here.
	engineHash := canonicalHashKey(addedHash)
	if !reInfoHash.MatchString(engineHash) {
		// The torrent is hydrated under the hash we asked for; drop it rather than
		// leaving it running with no stub pointing at it.
		dropped[hash] = false
		return nil, errf(http.StatusBadGateway, "gostorm returned a malformed info hash %q", addedHash)
	}
	if engineHash != hash {
		dropped[hash] = false
		return nil, errf(http.StatusBadGateway, "gostorm returned an info hash that does not match the request")
	}

	info, err := m.cfg.GoStorm.GetTorrentInfo(ctx, hash, wait)
	if err != nil || info == nil {
		dropped[hash] = false
		return nil, errf(http.StatusGatewayTimeout, "no metadata after %ds: %v", wait, err)
	}

	if req.AcceptFiles != nil {
		paths := make([]string, 0, len(info.FileStats))
		for _, f := range info.FileStats {
			paths = append(paths, f.Path)
		}
		if err := req.AcceptFiles(paths); err != nil {
			dropped[hash] = false
			return nil, &Error{Status: http.StatusUnprocessableEntity, Message: err.Error(), Err: err}
		}
	}

	// Persist before writing any stub. A process interrupted between these steps
	// leaves a cold override for the retry, even if it wrote only part of the pack.
	startedCold := false
	needsCold := warmPolicy == WarmCold && !policies.Cold(hash)
	prepare := func() error {
		if m.cfg.Replacements.Paused() {
			return replacementPaused()
		}
		if !needsCold || startedCold {
			return nil
		}
		if err := policies.set(hash, true, nil); err != nil {
			m.cfg.Logger.Warn("cannot persist the release warm policy", "hash", hash, "err", err)
			return errf(http.StatusServiceUnavailable, "cannot persist the release warm policy")
		}
		startedCold = true
		return nil
	}
	var res addResult
	if kind == "tv" {
		retry := req.Episode <= 0 && (warmPolicy == WarmCold || req.WarmPolicy != "" || req.EpisodeNumbering != "")
		res, err = m.addEpisodes(ctx, req, hash, info, dropped, retry, prepare, changed)
	} else {
		if recovery := m.cfg.Replacements; recovery != nil {
			recovery.mu.RLock()
			defer recovery.mu.RUnlock()
		}
		res.files, err = m.addMovie(req, hash, info, prepare)
		res.written = res.files
	}
	if err != nil {
		dropped[hash] = startedCold
		return nil, err
	}
	if len(res.files) == 0 && len(res.skipped) > 0 {
		// Every episode of the pack was refused: nothing was written, so nothing is
		// announced and the torrent goes unless another stub uses it. The metadata fetch
		// already happened: only a single episode is refused before any engine contact.
		dropped[hash] = false
		m.cfg.Logger.Info(fmt.Sprintf("[LibraryAPI] Kept %s: every episode of %s refused by replace=%s", req.Title, hash[:8], req.Replace), "title", req.Title, "hash", hash[:8], "replace", req.Replace)
		return &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: []AddedFile{},
			Decision: DecisionKept, Skipped: res.skipped, WarmPolicy: responsePolicy}, nil
	}
	files := res.files

	policies.recordFiles(hash, res.written)
	if startedCold {
		policies.notify(hash, true)
	}
	if res.unchanged {
		return &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: files, AlreadyPresent: true,
			Decision: DecisionAlreadyPresent, Skipped: res.skipped, WarmPolicy: responsePolicy}, nil
	}
	if len(res.written) > 0 {
		if m.cfg.OnAdded != nil {
			m.cfg.OnAdded(hash, res.written)
		}
		m.scheduleRefresh(m.section(kind))
	}
	m.cfg.Logger.Info(fmt.Sprintf("[LibraryAPI] Added %s %q (%s): %d file(s)", kind, req.Title, hash[:8], len(files)), "kind", kind, "title", req.Title, "hash", hash[:8])
	decision := DecisionAdded
	if len(res.replaced) > 0 {
		decision = DecisionReplaced
	}
	return &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: files,
		Decision: decision, Replaced: res.replaced, Skipped: res.skipped, WarmPolicy: responsePolicy}, nil
}

// alreadyPresent reports the stubs this request would create that are already on disk.
// A TV pack is never short-circuited: which episodes it holds is only known once the
// file list arrives.
func (m *Manager) alreadyPresent(kind, hash string, req AddRequest) ([]AddedFile, error) {
	if kind != "tv" {
		return m.findByHash(kind, hash)
	}
	if req.Episode <= 0 {
		return nil, nil
	}
	path := filepath.Join(m.cfg.TVDir, ShowFolderName(req.Title, req.FirstAirDate),
		fmt.Sprintf("Season.%02d", req.Season),
		EpisodeFilename(req.Title, req.Season, req.Episode, hash[:8]))
	root, err := m.openTVRoot()
	if err != nil {
		return nil, errf(http.StatusInternalServerError, "cannot open the TV library: %v", err)
	}
	if root == nil {
		return nil, nil
	}
	defer func() { _ = root.Close() }()
	rel, err := localMediaPath(m.cfg.TVDir, path)
	if err != nil {
		return nil, err
	}
	data, _, err := vfs.ReadStubBytesAt(root, rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errf(http.StatusInternalServerError, "cannot open the existing episode stub: %v", err)
	}
	// The name carries only eight digits of the hash: the stub's link says whose it is.
	st, _ := parseStub(data)
	if st.Hash != canonicalHashKey(hash) {
		return nil, nil
	}
	return []AddedFile{{
		Path: path, FusePath: m.fusePath(path), Size: st.Size, FileIndex: st.FileIndex,
		Season: req.Season, Episode: req.Episode,
	}}, nil
}

// lockHash serialises work on one info hash.
func (m *Manager) lockHash(hash string) func() { return m.hashLocks.Lock(canonicalHashKey(hash)) }

// validate normalises the request and returns the content kind and the info hash.
func (m *Manager) validate(req *AddRequest) (string, string, error) {
	kind := strings.ToLower(strings.TrimSpace(req.Type))
	switch kind {
	case "", "movie", "movies", "film":
		kind = "movie"
	case "tv", "show", "series", "episode":
		kind = "tv"
	default:
		return "", "", errf(http.StatusBadRequest, "unknown type %q: use movie or tv", req.Type)
	}

	req.Replace = strings.ToLower(strings.TrimSpace(req.Replace))
	switch req.Replace {
	case "":
		req.Replace = ReplaceAlways
	case ReplaceNever, ReplaceIfBetter, ReplaceAlways:
	default:
		return "", "", errf(http.StatusBadRequest, "unknown replace %q: use never, if-better or always", req.Replace)
	}
	req.WarmPolicy = strings.ToLower(strings.TrimSpace(req.WarmPolicy))
	switch req.WarmPolicy {
	case "":
	case WarmNormal, WarmCold:
		if m.cfg.WarmPolicies == nil {
			return "", "", errf(http.StatusServiceUnavailable, "the release warm policy store is unavailable")
		}
	default:
		return "", "", errf(http.StatusBadRequest, "warm_policy must be normal or cold")
	}

	req.EpisodeNumbering = strings.ToLower(strings.TrimSpace(req.EpisodeNumbering))
	if req.EpisodeNumbering != "" && (req.EpisodeNumbering != "absolute" || kind != "tv" || req.Season <= 0 || req.Episode != 0) {
		return "", "", errf(http.StatusBadRequest, "episode_numbering absolute requires a tv season pack")
	}

	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		return "", "", errf(http.StatusBadRequest, "title is required")
	}
	for _, d := range [...]struct{ field, value string }{
		{"release_date", req.ReleaseDate}, {"first_air_date", req.FirstAirDate},
	} {
		if d.value != "" && !reDate.MatchString(d.value) {
			return "", "", errf(http.StatusBadRequest, "%s %q is not a date: use YYYY or YYYY-MM-DD", d.field, d.value)
		}
	}
	if req.ReleaseTitle == "" {
		req.ReleaseTitle = req.Title
	}
	if req.ReleaseDate == "" && req.Year > 0 {
		req.ReleaseDate = fmt.Sprintf("%d", req.Year)
	}

	hash, magnet, err := resolveIdentity(req.Hash, req.Magnet)
	if err != nil {
		return "", "", err
	}
	req.Magnet = magnet

	if kind == "tv" {
		if req.Episode <= 0 && req.FileIndex > 0 {
			return "", "", errf(http.StatusBadRequest,
				"file_index needs an episode: a season pack files every file it can name")
		}
		if req.Season <= 0 {
			return "", "", errf(http.StatusBadRequest, "season is required for tv")
		}
		if req.DryRun && req.Episode <= 0 {
			return "", "", errf(http.StatusBadRequest,
				"dry_run needs an episode: a season pack's episodes are only known from the torrent's file list, which a dry run never fetches")
		}
		if m.cfg.Registry == nil {
			return "", "", errf(http.StatusServiceUnavailable,
				"the episode registry is unavailable: a tv stub added now would be deleted by the next sync")
		}
		if m.cfg.TVDir == "" {
			return "", "", errf(http.StatusServiceUnavailable, "no tv directory configured")
		}
	} else if m.cfg.MoviesDir == "" {
		return "", "", errf(http.StatusServiceUnavailable, "no movies directory configured")
	}
	return kind, hash, nil
}

func (m *Manager) addMovie(req AddRequest, hash string, info *TorrentStats, prepare func() error) ([]AddedFile, error) {
	file, err := m.pickFile(req.FileIndex, info.FileStats)
	if err != nil {
		return nil, err
	}

	path := m.moviePath(req, hash)
	if err := prepare(); err != nil {
		return nil, err
	}
	if err := m.writeStub(path, m.streamURL(hash, file.ID), file.Length, hash, req.IMDB); err != nil {
		return nil, errf(http.StatusInternalServerError, "cannot write %s: %v", filepath.Base(path), err)
	}
	return []AddedFile{{
		Path: path, FusePath: m.fusePath(path), Size: file.Length, FileIndex: file.ID,
	}}, nil
}

// moviePath is where an add of this release writes its stub; the name needs no file
// list, so a dry run can say it.
func (m *Manager) moviePath(req AddRequest, hash string) string {
	is4K := reIs4K.MatchString(req.ReleaseTitle)
	if req.Is4K != nil {
		is4K = *req.Is4K
	}
	name := BuildMovieFilename(MovieName{
		Title: req.Title, ReleaseDate: req.ReleaseDate, ReleaseTitle: req.ReleaseTitle,
		Is4K: is4K, Hash: hash,
	})
	return filepath.Join(m.cfg.MoviesDir, name)
}

var reIs4K = regexp.MustCompile(`(?i)2160p|\buhd\b|\b4k\b`)

// pickFile returns the requested file, or the largest video file when no index is given.
func (m *Manager) pickFile(index int, files []FileStat) (*FileStat, error) {
	if index > 0 {
		for i := range files {
			if files[i].ID == index {
				if !IsVideoFile(files[i].Path) {
					return nil, errf(http.StatusBadRequest, "file %d (%s) is not a video file", index, files[i].Path)
				}
				return &files[i], nil
			}
		}
		return nil, errf(http.StatusBadRequest, "the torrent has no file %d", index)
	}

	var best *FileStat
	skipped := 0
	for i := range files {
		if m.usable(files[i]) && (best == nil || files[i].Length > best.Length) {
			best = &files[i]
		} else if IsVideoFile(files[i].Path) && isSample(files[i]) {
			skipped++
		}
	}
	if best == nil {
		if skipped > 0 {
			return nil, errf(http.StatusUnprocessableEntity, "the torrent holds only a sample")
		}
		return nil, errf(http.StatusUnprocessableEntity, "the torrent holds no video file")
	}
	return best, nil
}

// replacementSample returns the indexes into the sorted episode list whose files
// the check reads: the one being replaced, then the first and the last regular
// episode. seasons holds each entry's season. Season-0 specials are never chosen as
// first or last, nor as the replaced one; the list holds only files that name an
// episode, so samples and extras never appear. A single-file release yields one
// index. A release of specials alone has nothing else to read, so the replaced
// special is read.
func replacementSample(seasons []int, replacing int) []int {
	var idx []int
	if seasons[replacing] > 0 {
		idx = append(idx, replacing)
	}
	first, last := -1, -1
	for i, s := range seasons {
		if s > 0 {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	for _, j := range []int{first, last} {
		if j >= 0 && len(idx) < replacementSampleSize && !slices.Contains(idx, j) {
			idx = append(idx, j)
		}
	}
	if len(idx) == 0 {
		idx = append(idx, replacing)
	}
	return idx
}

// readReplacementSample reads the head of every sampled file at once, under one
// shared timeout. Concurrent, so the worst case is one timeout, as for a single
// file, rather than three; at most replacementSampleSize reads run. The first
// failure cancels the others and is returned.
func (m *Manager) readReplacementSample(ctx context.Context, hash string, files []FileStat) error {
	ctx, cancel := context.WithTimeout(ctx, replacementReadTimeout)
	defer cancel()
	errs := make(chan error, len(files))
	for _, f := range files {
		go func() {
			errs <- m.cfg.GoStorm.ReadFileHead(ctx, hash, f.ID, min(replacementReadBytes, f.Length))
		}()
	}
	var first error
	for range files {
		if err := <-errs; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	return first
}

// Verify the stub format and mount identity against the known torrent
// file. Exact size checks here do not choose a playback size policy.
func matchesEpisodeStream(data []byte, fi os.FileInfo, path, hash string, file FileStat) bool {
	limits := vfs.SizeLimits{Min: file.Length, Max: file.Length}
	meta, err := vfs.ParseMetadata(data, fi, path, limits)
	if err != nil || meta.Size <= 0 || meta.ImdbID != "" {
		return false
	}
	streamHash, index, ok := subtitleStreamIdentity(meta.URL)
	return ok && streamHash == hash && index == file.ID
}

func matchesLegacyEpisode(data []byte, fi os.FileInfo, row *metadb.EpisodeEntry, key, path, hash string, file FileStat) bool {
	return row != nil && row.EpisodeKey == key && row.FilePath == path && canonicalHashKey(row.Hash) == hash &&
		matchesEpisodeStream(data, fi, path, hash, file)
}

func (m *Manager) addEpisodes(ctx context.Context, req AddRequest, hash string, info *TorrentStats, dropped map[string]bool, retry bool, prepare func() error, changed func(string)) (addResult, error) {
	type episodeFile struct {
		file     FileStat
		season   int
		episode  int
		key      string
		path     string
		conflict bool
		planned  *metadb.EpisodeEntry
		inPlace  *stub
	}
	var wanted []episodeFile
	var hasConflict bool

	if req.Episode > 0 {
		file, err := m.pickFileForEpisode(req, info.FileStats)
		if err != nil {
			return addResult{}, err
		}
		wanted = append(wanted, episodeFile{file: *file, season: req.Season, episode: req.Episode})
	} else {
		for _, f := range info.FileStats {
			if !m.usable(f) {
				continue
			}
			// Season 0 with an episode is an explicit S00Exx special: it keeps season 0
			// and is filed under Season.00, never under the requested season.
			var season, episode int
			var conflict bool
			if req.EpisodeNumbering == "absolute" {
				season, episode = req.Season, absoluteEpisode(f.Path)
			} else {
				season, episode, conflict = packEpisodeCandidate(f.Path, req.Season)
				hasConflict = hasConflict || conflict
			}
			if episode == 0 {
				continue
			}
			wanted = append(wanted, episodeFile{file: f, season: season, episode: episode, conflict: conflict})
		}
		if len(wanted) == 0 {
			return addResult{}, errf(http.StatusUnprocessableEntity, "no episode file could be named in this torrent")
		}
	}

	// One episode, one stub: a pack carrying a proper next to the original would
	// otherwise write the same path twice, and a rollback could only half-undo it.
	// Keep the original largest file (first on a tie) for verification and
	// the best eligible file for a fresh add.
	best := map[[2]int]episodeFile{}
	eligible := map[[2]int]FileStat{}
	for _, w := range wanted {
		k := [2]int{w.season, w.episode}
		if cur, ok := best[k]; !ok || w.file.Length > cur.file.Length {
			best[k] = w
		}
		if hasConflict && !w.conflict {
			if cur, ok := eligible[k]; !ok || w.file.Length > cur.Length {
				eligible[k] = w.file
			}
		}
	}
	wanted = wanted[:0]
	for _, w := range best {
		wanted = append(wanted, w)
	}

	sort.Slice(wanted, func(i, j int) bool {
		if wanted[i].season != wanted[j].season {
			return wanted[i].season < wanted[j].season
		}
		return wanted[i].episode < wanted[j].episode
	})

	tvRoot, err := m.openTVRoot()
	if err != nil {
		return addResult{}, errf(http.StatusInternalServerError, "cannot open the TV library: %v", err)
	}
	defer func() {
		if tvRoot != nil {
			_ = tvRoot.Close()
		}
	}()
	// One planning read per episode settles the legacy key, replace policy
	// and readability sample. Read the row again only at the write boundary.
	showDir := filepath.Join(m.cfg.TVDir, ShowFolderName(req.Title, req.FirstAirDate))
	var skipped []SkippedFile
	allowed := wanted[:0]
	// Within this show and release each episode has a distinct basename.
	// An unrelated registry key may also point at one of these files.
	type packOutput struct {
		rel      string
		verified os.FileInfo
	}
	outputs := map[string]packOutput{}
	var sharedPath, preserving bool
	replacing := -1
	for _, w := range wanted {
		key, err := m.episodeKey(req.Title, w.season, w.episode)
		if err != nil {
			return addResult{}, errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v",
				EpisodeKey(req.Title, w.season, w.episode), err)
		}
		w.key = key
		w.path = filepath.Join(showDir, fmt.Sprintf("Season.%02d", w.season),
			EpisodeFilename(req.Title, w.season, w.episode, hash[:8]))
		prev, _, err := m.cfg.Registry.GetEpisode(key)
		if err != nil {
			return addResult{}, errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v", key, err)
		}
		if w.conflict {
			matched := false
			if tvRoot != nil && prev != nil && prev.FilePath == w.path {
				rel, err := localMediaPath(m.cfg.TVDir, w.path)
				if err != nil {
					return addResult{}, err
				}
				data, fi, err := vfs.ReadStubBytesAt(tvRoot, rel)
				matched = err == nil && matchesLegacyEpisode(data, fi, prev, key, w.path, hash, w.file)
				if matched {
					preserving = true
					outputs[strings.ToLower(filepath.Base(rel))] = packOutput{rel, fi}
				}
			}
			if !matched {
				file, ok := eligible[[2]int{w.season, w.episode}]
				if !ok {
					continue
				}
				w.file, w.conflict = file, false
			}
		}
		v, err := m.planEpisodeReplacement(tvRoot, req.Replace, key, w.path, hash, req.QualityScore, prev)
		if err != nil {
			return addResult{}, err
		}
		if v.refused {
			// A stale sibling row can also point at the release we kept.
			if v.kept != nil {
				rel, err := localMediaPath(m.cfg.TVDir, w.path)
				if err != nil {
					return addResult{}, err
				}
				outputs[strings.ToLower(filepath.Base(rel))] = packOutput{rel, v.kept}
			}
			skipped = append(skipped, SkippedFile{Season: w.season, Episode: w.episode, Reason: v.reason})
			continue
		}
		w.planned, w.inPlace = prev, v.inPlace
		sharedPath = sharedPath || w.inPlace != nil
		if replacing < 0 && prev != nil && prev.FilePath != "" && (filepath.Clean(prev.FilePath) != w.path || w.inPlace != nil) {
			if _, err := localMediaPath(m.cfg.TVDir, prev.FilePath); err == nil {
				replacing = len(allowed)
			}
		}
		allowed = append(allowed, w)
	}
	wanted = allowed
	if len(wanted) == 0 {
		if len(skipped) == 0 {
			return addResult{}, errf(http.StatusUnprocessableEntity, "no episode file could be named in this torrent")
		}
		return addResult{skipped: skipped}, nil
	}

	// A replacing release must deliver before the first write. One bounded
	// sample proves the release; later episodes need no second check.
	if replacing >= 0 {
		seasons := make([]int, len(wanted))
		// Preserved files are never eligible for a replacement read.
		for k := range wanted {
			if !wanted[k].conflict {
				seasons[k] = wanted[k].season
			}
		}
		var sample []FileStat
		for _, j := range replacementSample(seasons, replacing) {
			sample = append(sample, wanted[j].file)
		}
		if err := m.readReplacementSample(ctx, hash, sample); err != nil {
			m.cfg.Logger.Info(fmt.Sprintf("[LibraryAPI] replacement %s for %q delivered no data, existing files kept: %v", hash[:8], req.Title, err), "hash", hash[:8], "title", req.Title, "err", err)
			return addResult{}, errf(http.StatusUnprocessableEntity,
				"replacement release delivered no data (%v, limit %s); existing files kept", err, replacementReadTimeout)
		}
	}

	if tvRoot == nil {
		tvRoot, err = m.openTVRootForWrite()
		if err != nil {
			return addResult{}, errf(http.StatusInternalServerError, "cannot open the TV library: %v", err)
		}
	}
	// An in-place write temporarily hides the old release. Drain its probes
	// before checking ownership again, then keep removals out until commit
	// or rollback. Include other old paths in this pack so we never acquire
	// a second removal lock out of order or take the same one twice.
	recovery := m.cfg.Replacements
	journal := replacing >= 0 && recovery != nil
	if recovery != nil {
		if journal {
			if len(wanted) > maxReplacementEpisodes {
				return addResult{}, errf(http.StatusConflict, "too many episodes in one TV replacement")
			}
			recovery.mu.Lock()
			defer recovery.mu.Unlock()
		} else {
			recovery.mu.RLock()
			defer recovery.mu.RUnlock()
		}
		if recovery.Paused() {
			return addResult{}, replacementPaused()
		}
	}
	lockOwners := sharedPath || journal
	if lockOwners {
		var owners []string
		for _, w := range wanted {
			if w.inPlace != nil || journal {
				defer m.suspendProbes(w.path)()
			}
			if w.planned != nil && w.planned.FilePath != "" {
				owners = append(owners, canonicalHashKey(w.planned.Hash))
				if journal && w.planned.FilePath != w.path && !rowOnlyPrior(m.cfg.TVDir, w.planned.FilePath) {
					defer m.suspendProbes(w.planned.FilePath)()
				}
			}
		}
		slices.Sort(owners)
		for _, owner := range slices.Compact(owners) {
			unlock, ok := m.removalLocks.TryLock(owner)
			if !ok {
				return addResult{}, errf(http.StatusConflict, "an episode is being removed during the add")
			}
			defer unlock()
		}
	}
	// A refused collision also needs cleanup protection, even though its
	// owner does not participate in the write locks.
	protectOutputs := hasConflict || sharedPath || len(outputs) != 0
	// Keep one rooted handle per occupied season for backup, writing and
	// rollback. A symlink can change during any sibling's registration.
	pinned := make(map[string]*os.Root)
	defer func() {
		for _, parent := range pinned {
			_ = parent.Close()
		}
	}()
	pinSeason := func(dir string, create bool) (*os.Root, error) {
		if parent := pinned[dir]; parent != nil {
			return parent, nil
		}
		parent, err := tvRoot.OpenRoot(dir)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err := tvRoot.MkdirAll(dir, 0755); err != nil {
				return nil, errf(http.StatusInternalServerError, "cannot create the season directory: %v", err)
			}
			parent, err = tvRoot.OpenRoot(dir)
		}
		if err != nil {
			return nil, errf(http.StatusConflict, "cannot open the season directory: %v", err)
		}
		pinned[dir] = parent
		return parent, nil
	}
	// The original parent can move after verification. Prefer the open
	// file identity, then check the current rooted paths for an alias.
	aliasesOutput := func(root *os.Root, name, rel string, target packOutput) (bool, error) {
		if target.rel == rel {
			return true, nil
		}
		other, err := root.Lstat(name)
		if err != nil {
			return false, err
		}
		if target.verified != nil && os.SameFile(other, target.verified) {
			return true, nil
		}
		if parent := pinned[filepath.Dir(target.rel)]; parent != nil {
			written, err := parent.Lstat(filepath.Base(target.rel))
			if err != nil || os.SameFile(other, written) {
				return err == nil, err
			}
		}
		current, err := tvRoot.Lstat(target.rel)
		return err == nil && os.SameFile(other, current), err
	}
	var out, written, complete []AddedFile
	// Keep the previous state needed to undo this call without touching healthy
	// stubs and rows that were skipped.
	type previous struct {
		entry           metadb.EpisodeEntry
		hadEntry        bool
		hadOtherStub    bool
		registryChanged bool
		stubWritten     bool
		published       []byte
		stubBytes       []byte
		stubMode        fs.FileMode
		inPlace         *stub
		root            *os.Root
		path            string
		rel             string
		key             string
	}
	undoStub := func(p previous) error {
		if !protectOutputs {
			if p.stubBytes == nil {
				return m.removeStub(p.path, func() error { return p.root.Remove(p.rel) })
			}
			return atomicfile.WriteFileAt(p.root, p.rel, p.stubBytes, p.stubMode)
		}
		// A probe can finish while unwinding the pack. Check our own
		// publication after draining it, before touching the file or row.
		defer m.suspendProbes(p.path)()
		current, _, err := vfs.ReadStubBytesAt(p.root, p.rel)
		if err != nil {
			return err
		}
		if !bytes.Equal(current, p.published) {
			return errors.New("episode changed during rollback")
		}
		if p.stubBytes == nil {
			err = p.root.Remove(p.rel)
		} else {
			err = atomicfile.WriteFileAt(p.root, p.rel, p.stubBytes, p.stubMode)
		}
		// The removal hook deletes every row naming this path, including
		// rows just restored for another episode. Evict only cached state.
		if m.cfg.InvalidateReplacedPath != nil {
			m.cfg.InvalidateReplacedPath(p.path)
		}
		return err
	}
	var prior []previous
	rollback := func() {
		// Check a later row's alias to a new output before removing it.
		if len(outputs) > 0 {
			slices.Reverse(prior)
		}
		for _, p := range prior {
			if p.stubWritten {
				if err := undoStub(p); err != nil {
					m.cfg.Logger.Warn("cannot undo the stub", "path", p.path, "err", err)
					if protectOutputs {
						continue
					}
				}
			}
			if !p.registryChanged {
				continue
			}
			var err error
			if p.hadEntry {
				// Only a confirmed alias can bypass the concurrent removal check.
				alias := false
				if p.hadOtherStub && len(outputs) > 0 {
					rel, pathErr := localMediaPath(m.cfg.TVDir, p.entry.FilePath)
					if target, ok := outputs[strings.ToLower(filepath.Base(rel))]; pathErr == nil && ok {
						alias, _ = aliasesOutput(tvRoot, rel, rel, target)
					}
				}
				err = m.restoreEpisode(tvRoot, p.key, p.entry, p.hadOtherStub && !alias)
			} else {
				err = m.cfg.Registry.DeleteEpisode(p.key)
			}
			if err != nil {
				m.cfg.Logger.Warn("cannot undo the registry entry", "key", p.key, "err", err)
			}
		}
	}

	// Only a verified old winner makes this an implicit retry. Cleanup
	// protects every output of a conflicting pack, even on a fresh add.
	retry = retry || preserving
	readyDirs := make(map[string]bool)
	var plans []replacementPlan
	var planBytes int
	for _, w := range wanted {
		path, key := w.path, w.key
		rel, err := localMediaPath(m.cfg.TVDir, path)
		if err != nil {
			rollback()
			return addResult{}, err
		}
		p := previous{path: path, root: tvRoot, rel: rel, key: key, inPlace: w.inPlace}
		var prev *metadb.EpisodeEntry
		var hadOtherStub bool
		if lockOwners {
			// All previous releases are locked, including during rollback.
			prev, _, err = m.cfg.Registry.GetEpisode(key)
			if err == nil && ((prev == nil) != (w.planned == nil) || prev != nil && *prev != *w.planned) {
				rollback()
				return addResult{}, errf(http.StatusConflict, "the registry entry for %s changed during the add", key)
			}
		} else {
			prev, hadOtherStub, err = m.episodeBeforeWrite(tvRoot, key, path)
		}
		if err != nil {
			rollback()
			return addResult{}, errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v", key, err)
		}
		if prev != nil {
			p.entry, p.hadEntry = *prev, true
			p.hadOtherStub = hadOtherStub
		}
		// Recheck before writing. A changed row must never bypass the policy.
		v, err := m.episodeReplacement(tvRoot, req.Replace, key, path, hash, req.QualityScore, prev)
		if err != nil {
			rollback()
			return addResult{}, err
		}
		if v.refused || (v.replacing != nil && replacing < 0) || (v.inPlace == nil) != (w.inPlace == nil) {
			rollback()
			return addResult{}, errf(http.StatusConflict, "the registry entry for %s changed during the add", key)
		}
		f := AddedFile{Path: path, FusePath: m.fusePath(path), Size: w.file.Length,
			FileIndex: w.file.ID, Season: w.season, Episode: w.episode}
		complete = append(complete, f)
		matched := false
		var original episodeFile
		if hasConflict {
			original = best[[2]int{w.season, w.episode}]
		}
		fallback := original.conflict && !w.conflict
		if fallback && w.inPlace == nil && prev != nil && filepath.Clean(prev.FilePath) == path && canonicalHashKey(prev.Hash) != hash {
			rollback()
			return addResult{}, errf(http.StatusConflict, "the registry entry for %s belongs to another release", key)
		}
		keepRow := retry && p.hadEntry && canonicalHashKey(p.entry.Hash) == hash && p.entry.FilePath == path
		if protectOutputs && !journal {
			p.root, err = pinSeason(filepath.Dir(rel), w.inPlace == nil && !w.conflict)
			if err != nil {
				rollback()
				return addResult{}, err
			}
			p.rel = filepath.Base(rel)
		}
		keepStub := false
		if data, fi, err := vfs.ReadStubBytesAt(p.root, p.rel); err == nil {
			p.stubBytes = data
			matched = original.conflict && matchesLegacyEpisode(data, fi, prev, key, path, hash, original.file)
			st, rerr := parseStub(p.stubBytes)
			keepStub = retry && rerr == nil && st.Hash == hash && st.FileIndex == f.FileIndex && st.Size == f.Size && st.IMDB == ""
			if keepStub && (preserving || fallback) {
				keepStub = matched || matchesEpisodeStream(data, fi, path, hash, w.file)
			}
			if keepStub && protectOutputs {
				outputs[strings.ToLower(filepath.Base(rel))] = packOutput{rel, fi}
			}
			if w.inPlace != nil {
				if rerr != nil || st != *w.inPlace || !matchesEpisodeStream(data, fi, path, st.Hash, FileStat{ID: st.FileIndex, Length: st.Size}) {
					rollback()
					return addResult{}, errf(http.StatusConflict, "the previous stub for %s changed during the add", key)
				}
			} else if st.Hash != "" && st.Hash != hash {
				rollback()
				return addResult{}, errf(http.StatusConflict, "the stub for S%02dE%02d belongs to another release", w.season, w.episode)
			}
			if keepStub && !journal {
				p.stubBytes = nil
			}
			p.stubMode = fi.Mode().Perm()
		} else if !errors.Is(err, fs.ErrNotExist) {
			rollback()
			return addResult{}, errf(http.StatusInternalServerError, "cannot back up the stub for S%02dE%02d: %v", w.season, w.episode, err)
		}
		if w.inPlace != nil && p.stubBytes == nil {
			rollback()
			return addResult{}, errf(http.StatusConflict, "the previous stub for %s disappeared during the add", key)
		}
		// The old choice can disappear or reappear after planning. Decide
		// from the same bytes backed up for this write in both directions.
		if matched != w.conflict {
			rollback()
			return addResult{}, errf(http.StatusConflict, "the existing episode for %s changed during the add", key)
		}
		if journal {
			entry := metadb.EpisodeEntry{
				EpisodeKey: key, QualityScore: req.QualityScore, Hash: hash,
				FilePath: path, Source: "api", Created: time.Now().Unix(), ShowIMDB: p.entry.ShowIMDB,
			}
			if keepRow || w.conflict {
				entry = p.entry
			}
			data := p.stubBytes
			if !keepStub && !w.conflict {
				data, err = encodeStub(m.streamURL(hash, w.file.ID), w.file.Length, hash, "")
				if err != nil {
					return addResult{}, errf(http.StatusInternalServerError, "cannot encode the replacement stub")
				}
				written = append(written, f)
			}
			planBytes += len(p.stubBytes) + len(data)
			if planBytes > maxJournalBytes {
				return addResult{}, errf(http.StatusConflict, "too much stub data for one TV replacement")
			}
			plans = append(plans, replacementPlan{update: metadb.EpisodeUpdate{Before: prev, After: entry},
				file: f, before: p.stubBytes, after: data})
			if !w.conflict && !(keepStub && keepRow) {
				prior = append(prior, p)
				out = append(out, f)
			}
			continue
		}
		if w.conflict || (keepStub && keepRow) {
			continue
		}
		if err := prepare(); err != nil {
			rollback()
			return addResult{}, err
		}
		if !keepStub {
			// Episode stubs leave imdb_id empty for the playback webhook matcher.
			data, err := encodeStub(m.streamURL(hash, w.file.ID), w.file.Length, hash, "")
			if err != nil {
				rollback()
				return addResult{}, errf(http.StatusInternalServerError, "cannot write the stub for S%02dE%02d: %v", w.season, w.episode, err)
			}
			if !bytes.Equal(p.stubBytes, data) {
				parent := filepath.Dir(rel)
				if !protectOutputs && !readyDirs[parent] {
					if err := tvRoot.MkdirAll(parent, 0755); err != nil {
						rollback()
						return addResult{}, errf(http.StatusInternalServerError, "cannot create the season directory: %v", err)
					}
					readyDirs[parent] = true
				}
				resume := m.suspendProbes(path)
				err := atomicfile.WriteFileAt(p.root, p.rel, data, 0644)
				resume()
				if err != nil {
					rollback()
					return addResult{}, errf(http.StatusInternalServerError, "cannot write the stub for S%02dE%02d: %v", w.season, w.episode, err)
				}
				p.stubWritten = true
				changed(path)
				if protectOutputs {
					p.published = data
				}
			}
			if protectOutputs {
				outputs[strings.ToLower(filepath.Base(rel))] = packOutput{rel: rel}
			}
			written = append(written, f)
		}
		out = append(out, f)
		prior = append(prior, p)
		// Preserve the show id already set by an earlier add. A correct row
		// also keeps its original score, source and creation time on repair.
		if !keepRow {
			prior[len(prior)-1].registryChanged = true
			if err := m.cfg.Registry.UpsertEpisode(key, metadb.EpisodeEntry{
				EpisodeKey: key, QualityScore: req.QualityScore, Hash: hash,
				FilePath: path, Source: "api", Created: time.Now().Unix(), ShowIMDB: p.entry.ShowIMDB,
			}); err != nil {
				rollback()
				return addResult{}, errf(http.StatusInternalServerError, "cannot register S%02dE%02d: %v", w.season, w.episode, err)
			}
		}
	}
	var replaced []ReplacedFile
	if journal {
		replaced, err = recovery.apply(req, hash, m.cfg.GoStormURL, plans, prepare)
		// Even a rolled-back rename may have been visible to a lookup.
		for _, plan := range plans {
			if plan.attempted {
				changed(plan.file.Path)
				if err != nil && m.cfg.InvalidateReplacedPath != nil {
					m.cfg.InvalidateReplacedPath(plan.file.Path)
				}
			}
			if plan.oldRemoved {
				changed(plan.update.Before.FilePath)
				if err != nil && m.cfg.InvalidateReplacedPath != nil {
					m.cfg.InvalidateReplacedPath(plan.update.Before.FilePath)
				}
			}
		}
		if err != nil {
			return addResult{}, err
		}
		for _, old := range replaced {
			// The transaction already published every row. The ordinary
			// removal hook would issue a second, path-wide registry delete.
			if m.cfg.InvalidateReplacedPath != nil {
				m.cfg.InvalidateReplacedPath(old.Path)
			}
			m.cfg.WarmPolicies.forgetFile(old.Hash, old.Path)
			if old.Hash != hash {
				dropped[old.Hash] = true
			}
		}
		// A locally replaced sibling can share the previous directory's
		// release. The other root is unavailable for a reference check.
		for _, plan := range plans {
			if old := plan.update.Before; old != nil && rowOnlyPrior(m.cfg.TVDir, old.FilePath) {
				delete(dropped, canonicalHashKey(old.Hash))
			}
		}
	}
	for i, f := range out {
		// The episode is back on disk: an open gap for it is stale.
		if gc, ok := m.cfg.Registry.(interface{ ClearEpisodeGap(string) error }); ok {
			key := prior[i].key
			keys := []string{key}
			if folded := EpisodeKey(req.Title, f.Season, f.Episode); folded != key {
				keys = append(keys, folded)
			} else if legacy := legacyEpisodeKey(req.Title, f.Season, f.Episode); legacy != key {
				keys = append(keys, legacy)
			}
			for _, k := range keys {
				if err := gc.ClearEpisodeGap(k); err != nil {
					m.cfg.Logger.Warn("cannot clear the gap", "key", k, "err", err)
				}
			}
		}
	}

	// The pack is complete: now the releases it replaced can go.
	if journal {
		return addResult{files: complete, written: written, replaced: replaced, skipped: skipped}, nil
	}
	for _, p := range prior {
		if old := p.inPlace; old != nil {
			// The new stub already occupies this path. Retire only the old identity.
			if m.cfg.InvalidateReplacedPath != nil {
				m.cfg.InvalidateReplacedPath(p.path)
			}
			m.cfg.WarmPolicies.forgetFile(old.Hash, p.path)
			dropped[old.Hash] = true
			replaced = append(replaced, ReplacedFile{Path: p.path, Hash: old.Hash, FileIndex: old.FileIndex})
			continue
		}
		if !p.hadEntry || p.entry.FilePath == "" || filepath.Clean(p.entry.FilePath) == p.path {
			continue
		}
		oldRel, err := localMediaPath(m.cfg.TVDir, p.entry.FilePath)
		if err != nil {
			// A persisted row can still name the previous TV directory.
			continue
		}
		oldRoot, oldName := tvRoot, oldRel
		if len(outputs) > 0 {
			if target, ok := outputs[strings.ToLower(filepath.Base(oldRel))]; ok {
				// Pin the checked parent until unlink. A directory alias may
				// change while cleanup waits for probes to finish.
				oldRoot, err = tvRoot.OpenRoot(filepath.Dir(oldRel))
				if err != nil {
					continue
				}
				oldName = filepath.Base(oldRel)
				if alias, err := aliasesOutput(oldRoot, oldName, oldRel, target); err != nil || alias {
					_ = oldRoot.Close()
					continue
				}
			}
		}
		oldHash := canonicalHashKey(p.entry.Hash)
		unlock := func() {}
		if !sharedPath {
			unlock = m.removalLocks.Lock(oldHash)
		}
		st, _ := readStubAt(oldRoot, oldName)
		old := ReplacedFile{Path: p.entry.FilePath, Hash: p.entry.Hash, FileIndex: st.FileIndex}
		_, statErr := oldRoot.Lstat(oldName)
		stubWasThere := statErr == nil
		err = m.removeStub(p.entry.FilePath, func() error { return oldRoot.Remove(oldName) })
		if oldRoot != tvRoot {
			_ = oldRoot.Close()
		}
		if err != nil {
			unlock()
			// Leaving it there keeps its torrent alive, which is the safe half of the
			// failure, but it is a leak either way.
			m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: cannot remove the replaced stub %s: %v", p.entry.FilePath, err), "file_path", p.entry.FilePath, "err", err)
			continue
		}
		m.cfg.WarmPolicies.forgetFile(oldHash, p.entry.FilePath)
		unlock()
		if stubWasThere { // a row whose stub was already gone replaced no file
			changed(old.Path)
			replaced = append(replaced, old)
		}
		if oldHash != "" && oldHash != hash {
			dropped[oldHash] = true
		}
	}
	return addResult{files: complete, written: written, unchanged: retry && len(out) == 0,
		replaced: replaced, skipped: skipped}, nil
}

// replaceDecision is the registry's answer for one episode.
type replaceDecision struct {
	refused   bool
	reason    string               // why it was refused
	replacing *metadb.EpisodeEntry // the row an allowed add would replace, nil when none
	inPlace   *stub                // the old stream when both releases share the destination
	kept      os.FileInfo          // verified identity of a refused in-place replacement
}

// A single-episode refusal and a preview use the same local evidence
// as real filing, before contacting the engine.
func (m *Manager) replaceVerdict(policy, key, path, hash string, score int) (replaceDecision, error) {
	prev, _, err := m.cfg.Registry.GetEpisode(key)
	if err != nil {
		return replaceDecision{}, errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v", key, err)
	}
	root, err := m.openTVRoot()
	if err != nil {
		return replaceDecision{}, errf(http.StatusInternalServerError, "cannot open the TV library: %v", err)
	}
	if root != nil {
		defer func() { _ = root.Close() }()
	}
	return m.planEpisodeReplacement(root, policy, key, path, hash, score, prev)
}

func (m *Manager) planEpisodeReplacement(root *os.Root, policy, key, path, hash string, score int, prev *metadb.EpisodeEntry) (replaceDecision, error) {
	// A foreign destination without its own matching row can never be
	// replaced. Check before sampling and again on the backed-up bytes.
	if root != nil && (prev == nil || filepath.Clean(prev.FilePath) != path || canonicalHashKey(prev.Hash) == hash) {
		rel, err := localMediaPath(m.cfg.TVDir, path)
		if err != nil {
			return replaceDecision{}, err
		}
		if st, err := readStubAt(root, rel); err == nil && st.Hash != "" && st.Hash != hash {
			return replaceDecision{}, errf(http.StatusConflict, "the existing stub and registry entry for %s disagree", key)
		}
	}
	return m.episodeReplacement(root, policy, key, path, hash, score, prev)
}

func (m *Manager) episodeReplacement(root *os.Root, policy, key, path, hash string, score int, prev *metadb.EpisodeEntry) (replaceDecision, error) {
	if prev == nil || prev.FilePath == "" || (filepath.Clean(prev.FilePath) == path && canonicalHashKey(prev.Hash) == hash) {
		return replaceDecision{}, nil
	}
	rel, err := localMediaPath(m.cfg.TVDir, prev.FilePath)
	if err != nil {
		return replaceDecision{}, nil
	}
	if root == nil {
		return replaceDecision{}, nil
	}
	var inPlace *stub
	var verified os.FileInfo
	// The path contains only eight hash digits. A different owner at the
	// same destination requires a matching registry row and confined stub.
	if filepath.Clean(prev.FilePath) == path && canonicalHashKey(prev.Hash) != hash {
		data, fi, err := vfs.ReadStubBytesAt(root, rel)
		if errors.Is(err, fs.ErrNotExist) {
			return replaceDecision{}, nil
		}
		st, parseErr := parseStub(data)
		if err != nil || parseErr != nil || prev.EpisodeKey != key || st.Hash != canonicalHashKey(prev.Hash) ||
			!strings.HasPrefix(st.Hash, hash[:8]) || !matchesEpisodeStream(data, fi, path, st.Hash, FileStat{ID: st.FileIndex, Length: st.Size}) {
			return replaceDecision{}, errf(http.StatusConflict, "the existing stub and registry entry for %s disagree", key)
		}
		inPlace, verified = &st, fi
	} else if _, err := root.Lstat(rel); errors.Is(err, fs.ErrNotExist) {
		return replaceDecision{}, nil
	} else if err != nil {
		return replaceDecision{}, errf(http.StatusInternalServerError, "cannot inspect the previous episode stub: %v", err)
	}
	switch policy {
	case ReplaceNever:
		return replaceDecision{refused: true, kept: verified, reason: "replace=never: the episode is already filed"}, nil
	case ReplaceIfBetter:
		if score <= 0 || score <= prev.QualityScore {
			return replaceDecision{refused: true, kept: verified, reason: fmt.Sprintf(
				"replace=if-better: quality_score %d is not greater than the stored %d", score, prev.QualityScore)}, nil
		}
	}
	return replaceDecision{replacing: prev, inPlace: inPlace}, nil
}

// dryRun answers a dry-run add from the stubs and the registry alone. It makes no
// engine call, writes nothing and calls no hook, so a private torrent is not announced
// by asking what an add would do. Files names where the stubs would go, with no
// fuse_path (nothing exists to link); the size and file index are what the request
// said, because the file list is not fetched.
func (m *Manager) dryRun(req AddRequest, kind, hash string) (*AddResponse, error) {
	resp := &AddResponse{Hash: hash, Title: req.Title, Type: kind, Files: []AddedFile{},
		DryRun: true, Readability: ReadabilityUnchecked, Decision: DecisionAdded}
	if kind == "movie" {
		resp.Files = append(resp.Files, AddedFile{Path: m.moviePath(req, hash), FileIndex: req.FileIndex})
		return resp, nil
	}
	// A base32 spelling slices differently in alreadyPresent's stub name than the hex
	// the engine reports, so a filed release can slip past it: look again by the hex
	// spelling, for the preview only (the real add keeps v0.1.0's behaviour).
	if existing, err := m.alreadyPresent(kind, canonicalHashKey(hash), req); err != nil {
		return nil, err
	} else if len(existing) > 0 {
		for i := range existing {
			existing[i].FusePath = ""
		}
		resp.Files, resp.AlreadyPresent, resp.Decision = existing, true, DecisionAlreadyPresent
		return resp, nil
	}
	key, err := m.episodeKey(req.Title, req.Season, req.Episode)
	if err != nil {
		return nil, errf(http.StatusServiceUnavailable, "cannot read the registry entry for %s: %v",
			EpisodeKey(req.Title, req.Season, req.Episode), err)
	}
	path := m.singleEpisodePath(req, hash)
	v, err := m.replaceVerdict(req.Replace, key, path, hash, req.QualityScore)
	if err != nil {
		return nil, err
	}
	if v.refused {
		resp.Decision = DecisionKept
		resp.Skipped = []SkippedFile{{Season: req.Season, Episode: req.Episode, Reason: v.reason}}
		return resp, nil
	}
	resp.Files = append(resp.Files, AddedFile{Path: path, FileIndex: req.FileIndex, Season: req.Season, Episode: req.Episode})
	if v.replacing != nil {
		resp.Decision = DecisionReplaced
		if old := v.inPlace; old != nil {
			resp.Replaced = []ReplacedFile{{Path: path, Hash: old.Hash, FileIndex: old.FileIndex}}
		} else {
			resp.Replaced = []ReplacedFile{{Path: v.replacing.FilePath, Hash: v.replacing.Hash,
				FileIndex: m.tvStubIndex(v.replacing.FilePath)}}
		}
	}
	return resp, nil
}

// singleEpisodePath is where a single-episode add of this release would write its stub.
// The tag is the hex spelling, as the engine reports it, so a base32 request names the
// stub the real add writes. Only the pre-engine check and the dry run use it.
func (m *Manager) singleEpisodePath(req AddRequest, hash string) string {
	hash = canonicalHashKey(hash)
	return filepath.Join(m.cfg.TVDir, ShowFolderName(req.Title, req.FirstAirDate),
		fmt.Sprintf("Season.%02d", req.Season),
		EpisodeFilename(req.Title, req.Season, req.Episode, hash[:8]))
}

// removeStub removes one stub and drops the FUSE layer's cached state for it.
func (m *Manager) removeStub(path string, remove func() error) error {
	defer m.suspendProbes(path)()
	if err := remove(); err != nil && !os.IsNotExist(err) {
		return err
	}
	if m.cfg.InvalidatePath != nil {
		m.cfg.InvalidatePath(path)
	}
	return nil
}

// dropTorrentIfUnused removes a torrent only once no stub points at it any more: a
// season pack is one torrent behind many episodes, and removing one episode must not
// make the others unstreamable.
//
// It holds the hash lock while it looks and decides. Without it an Add of the same hash,
// which holds that lock across the whole metadata wait with its stub not yet written,
// would look absent here and end up registered against a torrent this call had just
// removed; two concurrent Removes would both see the last stub gone and drop twice.
// It reports whether the torrent was dropped.
func (m *Manager) dropTorrentIfUnused(ctx context.Context, hash string) bool {
	return m.cleanupUnusedTorrent(ctx, canonicalHashKey(hash), false)
}

func (m *Manager) cleanupUnusedTorrent(ctx context.Context, hash string, clearPolicy bool) bool {
	// A stub that carries no hash identifies no torrent: the engine would be asked to
	// remove the empty hash.
	if hash == "" {
		return false
	}
	// A persisted policy needs a fresh verdict after any in-flight mutation. For
	// a normal release, its owner can decide whether the torrent is still needed.
	if clearPolicy && m.cfg.WarmPolicies.Cold(hash) {
		defer m.lockHash(hash)()
	} else {
		unlock, ok := m.hashLocks.TryLock(hash)
		if !ok {
			return false
		}
		defer unlock()
	}
	defer m.removalLocks.Lock(hash)()
	dropped, _ := m.dropTorrentIfUnusedLocked(ctx, hash, clearPolicy)
	return dropped
}

func (m *Manager) dropTorrentIfUnusedLocked(ctx context.Context, hash string, clearPolicy bool) (bool, string) {
	if m.cfg.Replacements.Paused() {
		return false, ""
	}
	for i, kind := range []string{"movie", "tv"} {
		if i == 1 && m.cfg.TVDir == m.cfg.MoviesDir {
			break
		}
		found, unreadable, err := m.scanByHash(kind, hash, true)
		if err != nil {
			m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: keeping torrent %s, cannot check its stubs: %v", hash, err), "hash", hash, "err", err)
			return false, ""
		}
		if len(found) > 0 {
			m.cfg.WarmPolicies.recordFiles(hash, found)
			return false, ""
		}
		// A stub that could not be read may be the one that links here (another
		// episode of a pack): the torrent stays until it can be read.
		if len(unreadable) > 0 {
			m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: keeping torrent %s, %d stub(s) could not be read and may use it (first: %s)", hash, len(unreadable), unreadable[0]), "hash", hash, "unreadable", len(unreadable), "first_unreadable", unreadable[0])
			return false, ""
		}
	}
	var warning string
	if clearPolicy && m.cfg.WarmPolicies.Cold(hash) {
		if err := m.cfg.WarmPolicies.set(hash, false, nil); err != nil {
			m.cfg.Logger.Warn("cannot clear the warm policy of the last removed stub", "hash", hash, "err", err)
			warning = fmt.Sprintf("removed the last stub of %s but could not clear its warm policy; retry with warm_policy normal at POST /api/library/policy", hash)
		}
	}
	return m.dropTorrent(ctx, hash), warning
}

// pickFileForEpisode prefers the file whose name carries the requested episode number;
// a single-episode torrent that does not name it falls back to the largest video file
// that names no episode.
// Of several files that name it, the largest wins: a release's Sample/ clip names the
// episode too, and when the torrent listed it first it was filed as the episode
// (Dezoxy fork). Season packs already keep the largest file per episode.
func (m *Manager) pickFileForEpisode(req AddRequest, files []FileStat) (*FileStat, error) {
	if req.FileIndex > 0 {
		file, err := m.pickFile(req.FileIndex, files)
		if err == nil && file.Length < vfs.MinFileSize && isSample(*file) {
			return nil, errf(http.StatusUnprocessableEntity, "file %d is a sample", req.FileIndex)
		}
		return file, err
	}
	var best *FileStat
	for i := range files {
		if !m.usable(files[i]) {
			continue
		}
		if season, episode := ParseSeasonEpisode(filepath.Base(files[i].Path)); episode == req.Episode &&
			season == req.Season && (best == nil || files[i].Length > best.Length) {
			best = &files[i]
		}
	}
	if best != nil {
		return best, nil
	}
	// Nothing names the episode: the largest video file that names no episode at all.
	// One that names another episode (or a special) is that episode's, never this one.
	var unnamed []FileStat
	for _, f := range files {
		if _, episode := ParseSeasonEpisode(filepath.Base(f.Path)); episode == 0 {
			unnamed = append(unnamed, f)
		}
	}
	file, err := m.pickFile(0, unnamed)
	if err != nil {
		return nil, errf(http.StatusUnprocessableEntity, "no file in the torrent names S%02dE%02d or names no episode: %v",
			req.Season, req.Episode, err)
	}
	return file, nil
}

func (m *Manager) section(kind string) int {
	if kind == "tv" {
		return m.cfg.TVSection
	}
	return m.cfg.MovieSection
}

// kindOf tells which media directory a path belongs to.
func (m *Manager) kindOf(path string) string {
	if m.cfg.TVDir != "" {
		if rel, err := filepath.Rel(filepath.Clean(m.cfg.TVDir), path); err == nil && !strings.HasPrefix(rel, "..") {
			return "tv"
		}
	}
	return "movie"
}

func (m *Manager) streamURL(hash string, fileID int) string {
	return fmt.Sprintf("%s/stream?link=%s&index=%d&play", m.cfg.GoStormURL, hash, fileID)
}

// fusePath is the stub's path as seen under the FUSE mount: the media directory's own
// name plus whatever is below it.
func (m *Manager) fusePath(path string) string {
	for _, dir := range m.mediaDirs() {
		if rel, err := filepath.Rel(dir, path); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(filepath.Join(filepath.Base(dir), rel))
		}
	}
	return filepath.ToSlash(path)
}

func (m *Manager) mediaDirs() []string {
	var dirs []string
	if m.cfg.MoviesDir != "" {
		dirs = append(dirs, filepath.Clean(m.cfg.MoviesDir))
	}
	if m.cfg.TVDir != "" {
		dirs = append(dirs, filepath.Clean(m.cfg.TVDir))
	}
	return dirs
}

// findByHash returns the stubs already on disk that link to this info hash. It matches
// the full 40-hex hash in each stub's own link, never the file name: older tools tagged
// movie stubs with the last 8 hash chars and episode stubs with the first 8, a
// deployment holds both kinds in either folder, and another torrent's stub can share
// the eight digits.
//
// Cost: one read of every .mkv stub under the folder, a few hundred bytes each, where
// the name match read none. A stub that does not parse, or links to no hash, is
// skipped and counted; the walk logs the count once.
func (m *Manager) findByHash(kind, hash string) ([]AddedFile, error) {
	out, _, err := m.scanByHash(kind, hash, false)
	return out, err
}

// walkStubPaths visits a missing root as an empty library and skips children
// removed during the walk. Other failures leave the walk incomplete.
func walkStubPaths(dir string, visit func(string, fs.FileInfo) error) error {
	if dir == "" {
		return nil
	}
	return filepath.Walk(dir, func(path string, info fs.FileInfo, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(strings.ToLower(path), ".mkv") {
			return nil
		}
		return visit(path, info)
	})
}

// Cleanup must see the same directory as filing, even when the configured
// root is a symlink. Pin it for both traversal and reads. WalkDir skips
// nested directory links. Keep this inventory separate from removal targets.
func walkCleanupStubs(dir string, visit func(string, stub, error) error) error {
	if dir == "" {
		return nil
	}
	before, err := os.Stat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		// An uncreated library is empty. A dangling configured link
		// is an incomplete scan, even with a trailing slash.
		if _, lerr := os.Lstat(filepath.Clean(dir)); errors.Is(lerr, fs.ErrNotExist) {
			return nil
		}
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	pinned, err := root.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(before, pinned) {
		return errors.New("media directory changed before cleanup")
	}
	err = fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(strings.ToLower(rel), ".mkv") {
			return err
		}
		name := filepath.FromSlash(rel)
		st, err := readStubAt(root, name)
		return visit(filepath.Join(dir, name), st, err)
	})
	if err != nil {
		return err
	}
	after, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !os.SameFile(pinned, after) {
		return errors.New("media directory changed during cleanup")
	}
	return nil
}

// scanByHash is findByHash that also returns the stubs it could not read (an I/O error
// or unparseable content), which are neither matches nor known not to match. Only the
// "is this torrent still used" check needs them; a stub that reads fine and carries no
// hash is in neither list.
func (m *Manager) scanByHash(kind, hash string, cleanup bool) (out []AddedFile, unreadable []string, err error) {
	dir := m.cfg.MoviesDir
	if kind == "tv" {
		dir = m.cfg.TVDir
	}
	// readStub lowercases the link's hash; compare it with the hex spelling, which is
	// also what a base32 request means.
	hash = canonicalHashKey(hash)
	skipped, firstSkipped := 0, ""
	visit := func(path string, st stub, rerr error) error {
		if errors.Is(rerr, fs.ErrNotExist) {
			return nil
		}
		if rerr != nil {
			unreadable = append(unreadable, path)
		}
		if st.Hash == "" {
			if skipped == 0 {
				firstSkipped = path
			}
			skipped++
			return nil
		}
		if st.Hash != hash {
			return nil
		}
		season, episode := ParseSeasonEpisode(filepath.Base(path))
		out = append(out, AddedFile{
			Path: path, FusePath: m.fusePath(path), Size: st.Size,
			FileIndex: st.FileIndex, Season: season, Episode: episode,
		})
		return nil
	}
	if cleanup {
		err = walkCleanupStubs(dir, visit)
	} else {
		err = walkStubPaths(dir, func(path string, _ fs.FileInfo) error {
			st, err := readStub(path)
			return visit(path, st, err)
		})
	}
	if skipped > 0 {
		m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: skipped %d stub(s) under %s with no readable hash (first: %s)", skipped, dir, firstSkipped), "skipped", skipped, "dir", dir, "first_skipped", firstSkipped)
	}
	if err != nil {
		return nil, nil, errf(http.StatusInternalServerError, "cannot read %s: %v", dir, err)
	}
	return out, unreadable, nil
}

// Remove deletes the stubs for a title, the torrent behind them, and the registry
// entries pointing at them.
func (m *Manager) Remove(ctx context.Context, req RemoveRequest) (*RemoveResponse, error) {
	if m.cfg.Replacements.Paused() {
		return nil, replacementPaused()
	}
	switch strings.ToLower(strings.TrimSpace(req.Type)) {
	case "", "movie", "movies", "film", "tv", "show", "series", "episode":
	default:
		return nil, errf(http.StatusBadRequest, "unknown type %q: use movie or tv", req.Type)
	}
	var targets []string
	var hash string
	var pathRoot *os.Root
	var pathRel string
	// Match the add order: release hash, publication barrier, removal.
	// Holding a removal lock while waiting for the barrier could deadlock
	// a fresh pack that is still checking its previous registry rows.
	lockRemoval := func(hash string) func() {
		recovery := m.cfg.Replacements
		if recovery != nil {
			recovery.mu.RLock()
		}
		var unlock func()
		if hash != "" {
			unlock = m.removalLocks.Lock(hash)
		}
		return func() {
			if unlock != nil {
				unlock()
			}
			if recovery != nil {
				recovery.mu.RUnlock()
			}
		}
	}

	switch {
	case req.Path != "":
		path, root, rel, err := m.resolveInsideMediaDirs(req.Path)
		if err != nil {
			return nil, err
		}
		targets = []string{path}
		pathRoot, pathRel = root, rel
		defer func() { _ = pathRoot.Close() }()
		st, _ := readStubAt(pathRoot, pathRel)
		hash = st.Hash
		if hash != "" {
			defer m.lockHash(hash)()
		}
		defer lockRemoval(hash)()
	case req.Hash != "":
		hash = strings.ToLower(strings.TrimSpace(req.Hash))
		if !reInfoHash.MatchString(hash) {
			return nil, errf(http.StatusBadRequest, "malformed info hash %q", hash)
		}
		hash = canonicalHashKey(hash)
		defer m.lockHash(hash)()
		defer lockRemoval(hash)()
		found, err := m.filedRelease(hash)
		if err != nil {
			return nil, err
		}
		for _, f := range found {
			targets = append(targets, f.Path)
		}
		if len(targets) == 0 {
			return nil, errf(http.StatusNotFound, "no stub carries hash %s", hash)
		}
	default:
		return nil, errf(http.StatusBadRequest, "path or hash is required")
	}

	resp := &RemoveResponse{Removed: []string{}}
	var failed []string
	walkRoots := make(map[string]*os.Root)
	defer func() {
		for _, root := range walkRoots {
			_ = root.Close()
		}
	}()
	for _, path := range targets {
		if m.cfg.Replacements.Paused() {
			return nil, replacementPaused()
		}
		root, rel := pathRoot, pathRel
		if root == nil {
			var err error
			root, rel, err = m.openWalkedMediaStub(path, walkRoots)
			if err != nil {
				m.cfg.Logger.Warn("cannot open the media root for removal", "path", path, "err", err)
				failed = append(failed, path)
				continue
			}
		}
		st, _ := readStubAt(root, rel)
		if st.Hash != hash && st.Hash != "" {
			return nil, errf(http.StatusConflict, "the release at the requested path changed during removal")
		}
		if err := m.removeStub(path, func() error { return root.Remove(rel) }); err != nil {
			m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: cannot delete %s: %v", path, err), "path", path, "err", err)
			failed = append(failed, path)
			continue
		}
		m.cfg.WarmPolicies.forgetFile(hash, path)
		if req.Blacklist {
			if w := m.blacklist(path, hash); w != "" {
				m.cfg.Logger.Warn(fmt.Sprintf("[LibraryAPI] WARNING: %s", w), "w", w)
				resp.Warnings = append(resp.Warnings, w)
			}
		}
		m.forgetEpisode(path)
		resp.Removed = append(resp.Removed, path)
	}

	// Only now, with the stubs gone, is it safe to decide which torrents nobody needs.
	if hash != "" && len(resp.Removed) > 0 {
		if _, warning := m.dropTorrentIfUnusedLocked(ctx, hash, true); warning != "" {
			resp.Warnings = append(resp.Warnings, warning)
		}
	}

	for _, path := range resp.Removed {
		m.scheduleRefresh(m.section(m.kindOf(path)))
	}
	m.cfg.Logger.Info(fmt.Sprintf("[LibraryAPI] Removed %d stub(s)", len(resp.Removed)))
	if len(failed) > 0 {
		return nil, errf(http.StatusInternalServerError,
			"removed %d stub(s), cannot delete: %s", len(resp.Removed), strings.Join(failed, ", "))
	}
	return resp, nil
}

// blacklist records a removal for good; a non-empty result says why it could not.
func (m *Manager) blacklist(path, hash string) string {
	switch {
	case m.cfg.Blacklist == nil:
		return fmt.Sprintf("%s removed but not blacklisted: no blacklist is configured", path)
	case hash == "":
		return fmt.Sprintf("%s removed but not blacklisted: its stub carries no info hash", path)
	}
	if err := m.cfg.Blacklist(path, hash); err != nil {
		return fmt.Sprintf("%s removed but not blacklisted: %v", path, err)
	}
	return ""
}

func (m *Manager) forgetEpisode(path string) {
	if m.cfg.Registry == nil {
		return
	}
	if err := m.cfg.Registry.DeleteEpisodesByFilePath(path); err != nil {
		m.cfg.Logger.Warn("cannot unregister the removed stub", "path", path, "err", err)
	}
}

// episodeBeforeWrite distinguishes an already-stubless row from a previous
// stub a concurrent removal might delete before rollback.
func (m *Manager) episodeBeforeWrite(root *os.Root, key, path string) (*metadb.EpisodeEntry, bool, error) {
	entry, _, err := m.cfg.Registry.GetEpisode(key)
	if err != nil || entry == nil || entry.FilePath == "" || entry.FilePath == path {
		return entry, false, err
	}
	rel, err := localMediaPath(m.cfg.TVDir, entry.FilePath)
	if err != nil {
		return entry, false, nil
	}
	defer m.removalLocks.Lock(canonicalHashKey(entry.Hash))()
	if _, err := root.Lstat(rel); !errors.Is(err, fs.ErrNotExist) {
		return entry, true, err
	}
	// If removal won the lock after the first read, its conditional delete
	// has completed. Only restore an orphaned row if it actually remains.
	entry, _, err = m.cfg.Registry.GetEpisode(key)
	return entry, false, err
}

func (m *Manager) restoreEpisode(root *os.Root, key string, entry metadb.EpisodeEntry, hadOtherStub bool) error {
	if hadOtherStub {
		rel, err := localMediaPath(m.cfg.TVDir, entry.FilePath)
		if err != nil {
			return err
		}
		hash := canonicalHashKey(entry.Hash)
		defer m.removalLocks.Lock(hash)()
		st, err := readStubAt(root, rel)
		if errors.Is(err, fs.ErrNotExist) || (st.Hash != "" && st.Hash != hash) {
			// Its removal must survive this replacement's rollback.
			return m.cfg.Registry.DeleteEpisode(key)
		}
	}
	return m.cfg.Registry.UpsertEpisode(key, entry)
}

// resolveInsideMediaDirs accepts an absolute path, a path relative to a media
// directory, or the fuse_path the add response returned ("movies/x.mkv"), and refuses
// anything that escapes the configured directories.
func (m *Manager) resolveInsideMediaDirs(path string) (string, *os.Root, string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil, "", errf(http.StatusBadRequest, "empty path")
	}
	candidates := []string{path}
	if !filepath.IsAbs(path) {
		for _, dir := range m.mediaDirs() {
			candidates = append(candidates,
				filepath.Join(filepath.Dir(dir), path),
				filepath.Join(dir, path))
		}
	}

	inBounds := ""
	escapes := false // a candidate whose real parent is outside beats a missing one
	for _, c := range candidates {
		clean := filepath.Clean(c)
		if !filepath.IsAbs(clean) || !m.insideMediaDirs(clean) {
			continue
		}
		// Before the Stat, so an outside path answers the same whether or not it exists.
		inside, missing := m.parentResolvesInside(clean)
		if missing && inBounds == "" {
			inBounds = clean
		}
		if !inside {
			escapes = escapes || !missing
			continue
		}
		if root, rel, err := m.openAliasedMediaStub(clean); err == nil {
			info, err := root.Lstat(rel)
			if err == nil {
				if info.IsDir() || !strings.HasSuffix(strings.ToLower(clean), ".mkv") {
					_ = root.Close()
					return "", nil, "", errf(http.StatusBadRequest, "%s is not a stub file", path)
				}
				return clean, root, rel, nil
			}
			_ = root.Close()
		}
		if inBounds == "" {
			inBounds = clean
		}
	}
	if inBounds != "" && !escapes {
		return "", nil, "", errf(http.StatusNotFound, "no stub at %s", path)
	}
	return "", nil, "", errf(http.StatusBadRequest, "%s is outside the media directories", path)
}

func (m *Manager) insideMediaDirs(clean string) bool {
	return insideAny(m.mediaDirs(), clean)
}

// insideAny reports whether clean is, lexically, at or below one of dirs.
func insideAny(dirs []string, clean string) bool {
	for _, dir := range dirs {
		if rel, err := filepath.Rel(dir, clean); err == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// parentResolvesInside reports whether clean's parent directory, with symlinks
// resolved, lies inside a media directory that is resolved too: a symlinked directory
// under the media directories must not carry a removal out of them. This classifies
// candidates. The caller uses the same open root and relative path to inspect, read
// and remove the final entry without following a final symlink.
//
// Resolution starts at the nearest ancestor that exists, so what lies behind a link
// never shows in the answer: everything past a link that leaves the media directories,
// a dangling link included, is not inside and not missing. Missing means nothing can be
// deleted there and the caller answers 404: a gap or a file used as a directory inside
// the media directories, or a media directory that is absent or a dangling link. The walk
// never climbs above a media directory.
func (m *Manager) parentResolvesInside(clean string) (inside, missing bool) {
	dirs := m.mediaDirs()
	parent := filepath.Dir(clean)
	if !insideAny(dirs, parent) {
		return false, false
	}
	p := parent
	for {
		_, err := os.Lstat(p)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return false, false
		}
		if slices.Contains(dirs, p) {
			return false, true
		}
		p = filepath.Dir(p)
	}
	target, err := filepath.EvalSymlinks(p)
	if err != nil {
		return false, slices.Contains(dirs, p) && errors.Is(err, fs.ErrNotExist)
	}
	var resolved []string
	for _, dir := range dirs {
		if r, err := filepath.EvalSymlinks(dir); err == nil {
			resolved = append(resolved, r)
		}
	}
	if !insideAny(resolved, target) {
		return false, false
	}
	return p == parent, p != parent
}

// List reports the stubs on disk. It is how a client with no filesystem access knows
// what the library already holds.
func (m *Manager) List(kind string) ([]Item, error) {
	return m.list(kind, false)
}

// The parser accepts old and malformed URLs for compatibility. Require an
// explicit file from a canonical stream URL before associating observations.
// Match the Dashboard display cap without truncating the Core list itself.
func (m *Manager) listEvidence(st stub, url string, row int) *ListEvidence {
	if m.cfg.ListEvidence == nil || row >= 50000 || st.Hash == "" || st.FileIndex <= 0 ||
		st.Size <= 0 || st.Size > 1<<53-1 || !strings.EqualFold(url, m.streamURL(st.Hash, st.FileIndex)) {
		return nil
	}
	e := m.cfg.ListEvidence(st.Hash, st.FileIndex, st.Size)
	if e == (ListEvidence{}) {
		return nil
	}
	return &e
}

func (m *Manager) list(kind string, withEvidence bool) ([]Item, error) {
	dir := m.cfg.MoviesDir
	if strings.HasPrefix(strings.ToLower(kind), "tv") {
		dir = m.cfg.TVDir
	}
	items := []Item{}
	if dir == "" {
		return items, nil
	}
	slot := 0
	if dir == m.cfg.TVDir && dir != m.cfg.MoviesDir {
		slot = 1
	}
	var linked map[string]struct{}
	if m.cfg.Linked != nil {
		linked = m.cfg.Linked()
	}
	unlinked := 0
	err := walkStubPaths(dir, func(path string, info fs.FileInfo) error {
		st, url, rerr := readStubURL(path)
		if errors.Is(rerr, fs.ErrNotExist) {
			return nil
		}
		season, episode := ParseSeasonEpisode(filepath.Base(path))
		it := Item{
			Path: path, FusePath: m.fusePath(path), Size: st.Size, Hash: st.Hash,
			IMDB: st.IMDB, FileIndex: st.FileIndex, Season: season, Episode: episode,
			ModTime: info.ModTime(),
		}
		it.WarmPolicy = m.cfg.WarmPolicies.policy(st.Hash)
		if withEvidence && rerr == nil {
			it.ListEvidence = m.listEvidence(st, url, len(items))
		}
		if linked != nil {
			_, ok := linked[filepath.Base(path)]
			it.Linked = &ok
			if !ok {
				unlinked++
			}
		}
		items = append(items, it)
		return nil
	})
	if err != nil {
		return nil, errf(http.StatusInternalServerError, "cannot read %s: %v", dir, err)
	}
	if linked != nil {
		m.unlinked[slot].Store(&unlinked)
	} else {
		m.unlinked[slot].Store(nil)
	}
	return items, nil
}

// UnlinkedStubs is the number of stubs no library symlink points at, as of the last
// list of movies and the last list of tv. It reads no disk. It reports false until both
// have been listed with a linked set to compare against.
func (m *Manager) UnlinkedStubs() (int, bool) {
	a, b := m.unlinked[0].Load(), m.unlinked[1].Load()
	if a == nil || b == nil {
		return 0, false
	}
	return *a + *b, true
}

// stub is what a virtual .mkv on disk says about itself.
type stub struct {
	Size      int64
	Hash      string
	IMDB      string
	FileIndex int
}

// tvStubIndex is the file index a TV stub carries, 0 when it cannot be read.
func (m *Manager) tvStubIndex(path string) int {
	rel, err := localMediaPath(m.cfg.TVDir, path)
	if err != nil {
		return 0
	}
	root, err := m.openTVRoot()
	if err != nil || root == nil {
		return 0
	}
	defer func() { _ = root.Close() }()
	st, _ := readStubAt(root, rel)
	return st.FileIndex
}

// readStub reads a stub file. Legacy line-based stubs carry the stream URL on the first
// line and nothing else. It returns the zero stub and the error when the file cannot be
// read or is JSON that does not parse: such a stub is unknown, which is not the same as
// a stub that reads fine and links to no hash (a nil error with an empty Hash).
func readStub(path string) (stub, error) {
	st, _, err := readStubURL(path)
	return st, err
}

func readStubURL(path string) (stub, string, error) {
	data, _, err := vfs.ReadStubBytes(path)
	if err != nil {
		return stub{}, "", err
	}
	return parseStubURL(data)
}

func parseStub(data []byte) (stub, error) {
	st, _, err := parseStubURL(data)
	return st, err
}

func parseStubURL(data []byte) (stub, string, error) {
	content := strings.TrimSpace(string(data))
	url := ""
	out := stub{}
	if strings.HasPrefix(content, "{") {
		var obj struct {
			URL  string `json:"url"`
			Size int64  `json:"size"`
			IMDB string `json:"imdb"`
		}
		if err := json.Unmarshal(data, &obj); err != nil {
			return stub{}, "", err
		}
		url, out.Size, out.IMDB = obj.URL, obj.Size, obj.IMDB
	} else {
		// Legacy line-based stub: URL, size, magnet, imdb id, one per line. The size
		// is there like in the JSON form, so reading only the URL would report every
		// one of these as a zero-byte entry with no id.
		lines := strings.Split(content, "\n")
		url = strings.TrimSpace(lines[0])
		if len(lines) > 1 {
			out.Size, _ = strconv.ParseInt(strings.TrimSpace(lines[1]), 10, 64)
		}
		if len(lines) > 3 && strings.HasPrefix(strings.TrimSpace(lines[3]), "tt") {
			out.IMDB = strings.TrimSpace(lines[3])
		} else if m := reStubIMDB.FindString(content); m != "" {
			out.IMDB = m
		}
	}

	// Older builds wrote the URL verbatim, hash in caps included, so normalise it:
	// everything downstream compares lowercase, and an empty hash would leave the
	// torrent in the engine and blacklist the release without its id.
	if m := reStubHash.FindStringSubmatch(url); len(m) > 1 {
		out.Hash = strings.ToLower(m[1])
	}
	if m := reStubIndex.FindStringSubmatch(url); len(m) > 1 {
		out.FileIndex, _ = strconv.Atoi(m[1])
	}
	return out, url, nil
}

// minVideoSize is the size below which a file named as a sample is dropped: a fixed
// 50 MiB, since release samples run to a few tens of MiB. It is separate from the VFS's
// own size floor for video stubs (internal/vfs/metadata_test.go), which guards opening.
const minVideoSize int64 = 50 << 20

var reSampleFolder = regexp.MustCompile(`(?i)^samples?$`)

var reSampleName = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])samples?(?:$|[^a-z0-9])`)

// isSample reports a file that is a sample by name (its own name or its immediate parent
// folder; not the root folder, which usually carries the title) and below minVideoSize.
// Samples were only dropped when a larger file named the same episode; a lone one was
// filed as the episode.
func isSample(f FileStat) bool {
	if f.Length >= minVideoSize {
		return false
	}
	p := filepath.ToSlash(f.Path)
	if reSampleName.MatchString(path.Base(p)) {
		return true
	}
	dir := path.Dir(p)
	parent := path.Base(dir)
	// A folder named just "Sample" is one anywhere. Any other parent counts only below
	// the root folder, which is the release's own name.
	if reSampleFolder.MatchString(parent) {
		return true
	}
	return strings.Contains(dir, "/") && reSampleName.MatchString(parent)
}

// usable reports whether f is a video file the add may file, logging a sample it skips.
func (m *Manager) usable(f FileStat) bool {
	if !IsVideoFile(f.Path) {
		return false
	}
	if isSample(f) {
		m.cfg.Logger.Info(fmt.Sprintf("[LibraryAPI] ignored sample %s (%d bytes)", f.Path, f.Length), "path", f.Path, "length", f.Length)
		return false
	}
	return true
}

// episodeKey returns the registry key to use for an episode of title. It is the folded
// key, except when the show was registered under the older form: its row is then
// replaced in place, not duplicated or re-keyed. The old key drops accented letters, so
// it is also another show's proper key (Elite's "lite" is Lite's). The legacy row is
// reused only when its stub sits in a show folder that folds to this title's key; any
// other row is someone else's and the folded key is used, which at worst leaves a
// duplicate, never a deleted stub.
func (m *Manager) episodeKey(title string, season, episode int) (string, error) {
	key := EpisodeKey(title, season, episode)
	legacy := legacyEpisodeKey(title, season, episode)
	if legacy == key {
		return key, nil
	}
	prev, ok, err := m.cfg.Registry.GetEpisode(legacy)
	if err != nil {
		return key, err
	}
	if ok && prev != nil && EpisodeKey(ShowNameFromEpisodePath(prev.FilePath), season, episode) == key {
		return legacy, nil
	}
	return key, nil
}
