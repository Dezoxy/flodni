package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/usenet"
	"flodni/internal/usenet/retention"
)

// The mount can serve ordinary files from source. Check both the configured
// paths and the physical paths before creating any state. For a new catalog
// the nearest existing ancestor tells us where MkdirAll would create it.
func outsideUsenetSource(source, target string) bool {
	inside, known := usenetSourcePath(source, target)
	return known && !inside
}

func usenetSourcePath(source, target string) (inside, known bool) {
	contains := func(root, path string) (bool, bool) {
		base, baseErr := filepath.Abs(root)
		name, nameErr := filepath.Abs(path)
		rel, err := filepath.Rel(base, name)
		if baseErr != nil || nameErr != nil || err != nil {
			return false, false
		}
		return filepath.IsLocal(rel), true
	}
	if inside, known := contains(source, target); inside || !known {
		return inside, known
	}
	target = existingUsenetAnchor(target)
	root, rootErr := filepath.EvalSymlinks(source)
	path, pathErr := filepath.EvalSymlinks(target)
	if rootErr != nil {
		return false, false
	}
	if pathErr == nil {
		return contains(root, path)
	}
	// An existing symlink to a missing file still gives enough information
	// to reject a key under the source. Keep all other unresolved paths
	// unknown so the existing provider and catalog checks fail closed.
	for i := 0; i < 40 && errors.Is(pathErr, os.ErrNotExist); i++ {
		link, err := os.Readlink(target)
		if err != nil {
			break
		}
		if !filepath.IsAbs(link) {
			link = filepath.Join(filepath.Dir(target), link)
		}
		if inside, _ := contains(source, link); inside {
			return true, true
		}
		target = existingUsenetAnchor(link)
		path, pathErr = filepath.EvalSymlinks(target)
		if pathErr == nil {
			if inside, _ := contains(root, path); inside {
				return true, true
			}
		}
	}
	return false, false
}

func existingUsenetAnchor(path string) string {
	for {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return path
		}
		path = filepath.Dir(path)
	}
}

// An explicit opt-in must be a single JSON boolean. Decoding directly to
// bool would silently accept null and repeated, conflicting values.
type usenetOptIn struct {
	seen, enabled bool
}

func (opt *usenetOptIn) UnmarshalJSON(data []byte) error {
	if opt.seen || (string(data) != "true" && string(data) != "false") {
		return errors.New("expected a single boolean")
	}
	opt.seen, opt.enabled = true, string(data) == "true"
	return nil
}

type usenetProviderConfig struct {
	IdentifyObfuscated          bool
	Address, Username, Password string
	Connections                 int
	CatalogQuotaBytes           int64
}

// Provider credentials stay outside the panel's readable, writable config.
// As with the API tokens, read them only at startup and never log file data.
func loadUsenetProviderConfig(path string) (usenetProviderConfig, error) {
	const limit = 16 << 10
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return usenetProviderConfig{}, errors.New("cannot open FLODNI_USENET_CONFIG")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return usenetProviderConfig{}, errors.New("FLODNI_USENET_CONFIG must be a regular file accessible only by its owner")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return usenetProviderConfig{}, errors.New("cannot read FLODNI_USENET_CONFIG within 16 KiB")
	}
	var cfg struct {
		Address            string          `json:"address"`
		Username           string          `json:"username"`
		Password           string          `json:"password"`
		Connections        json.RawMessage `json:"connections"`
		CatalogQuotaBytes  json.RawMessage `json:"catalog_quota_bytes"`
		IdentifyObfuscated usenetOptIn     `json:"identify_obfuscated"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return usenetProviderConfig{}, errors.New("invalid FLODNI_USENET_CONFIG JSON")
	}
	result := usenetProviderConfig{
		IdentifyObfuscated: cfg.IdentifyObfuscated.enabled,
		Address:            cfg.Address, Username: cfg.Username, Password: cfg.Password,
		Connections: usenet.DefaultProviderConnections, CatalogQuotaBytes: usenet.DefaultCatalogQuotaBytes,
	}
	if cfg.Connections != nil {
		var count int
		if err := json.Unmarshal(cfg.Connections, &count); err != nil {
			return usenetProviderConfig{}, errors.New("NNTP connections must be an integer")
		}
		if err := usenet.ValidateProviderConnections(count); err != nil {
			return usenetProviderConfig{}, err
		}
		result.Connections = count
	}
	if cfg.CatalogQuotaBytes != nil {
		var quota int64
		if err := json.Unmarshal(cfg.CatalogQuotaBytes, &quota); err != nil || quota <= 0 || quota > usenet.MaxCatalogQuotaBytes {
			return usenetProviderConfig{}, errors.New("Usenet catalog quota outside allowed range")
		}
		result.CatalogQuotaBytes = quota
	}
	return result, nil
}

// auth is the same immutable store used by the control gate. A panel
// configuration update cannot change the gate or enable an open NZB upload.
func startUsenet(path, source, state string, auth *apiauth.Tokens) (*usenetRuntime, func(), error) {
	result := &usenetRuntime{enabled: path != ""}
	noop := func() {}
	keyPath := os.Getenv(usenetArchiveKeyEnv)
	if keyPath != "" {
		if inside, _ := usenetSourcePath(source, keyPath); inside {
			return nil, nil, errors.New("Usenet archive key file must be outside the source directory")
		}
	}
	if path == "" {
		return result, noop, nil
	}
	if auth.Mode() != apiauth.ModeScoped && auth.Mode() != apiauth.ModeLegacyToken {
		return nil, nil, errors.New("Usenet requires control API authentication")
	}
	if _, err := os.Lstat(filepath.Join(source, usenetRootName)); !errors.Is(err, os.ErrNotExist) {
		return nil, nil, errors.New("cannot reserve usenet under the mount, check the source directory for a conflicting entry")
	}
	dir := filepath.Join(state, "usenet")
	if !filepath.IsAbs(path) || !outsideUsenetSource(source, path) || !outsideUsenetSource(source, dir) {
		return nil, nil, errors.New("FLODNI_USENET_CONFIG and the Usenet catalog must be outside the source directory")
	}
	result.catalogQuota = usenet.DefaultCatalogQuotaBytes
	cfg, err := loadUsenetProviderConfig(path)
	if err != nil {
		result.reason = "provider_config_invalid"
		result.detail = err.Error() // The loader returns only fixed diagnostics without file data.
		return result, noop, nil
	}
	result.catalogQuota, result.connections = cfg.CatalogQuotaBytes, cfg.Connections
	provider, err := usenet.NewProviderWithConnections(context.Background(), cfg.Address, cfg.Username, cfg.Password, cfg.Connections)
	if err != nil {
		result.reason = "provider_config_invalid"
		result.detail = "cannot initialize the configured NNTP provider"
		return result, noop, nil
	}
	catalogLock, lockErr := retention.LockDaemon(dir)
	stop := sync.OnceFunc(func() {
		result.schedule.close()
		if err := provider.Close(); err != nil {
			logger.Warn("[Usenet] failed to close provider")
		}
		if catalogLock != nil {
			_ = catalogLock.Close()
		}
	})
	if lockErr != nil {
		stop()
		result.reason = "catalog_unavailable"
		return result, noop, nil
	}
	result.retention = retention.ReadReport(dir)
	var key []byte
	var keyErr error
	if keyPath != "" {
		if inside, _ := usenetSourcePath(state, keyPath); inside {
			keyErr = errors.New("Usenet archive key file must be outside the daemon state directory")
		} else {
			key, keyErr = loadUsenetArchiveKey(source, keyPath)
		}
		defer clear(key)
	}
	lib, err := usenet.OpenWithArchiveKey(dir, provider, cfg.CatalogQuotaBytes, key)
	if errors.Is(err, usenet.ErrInvalidArchiveKey) {
		keyErr = err
		lib, err = usenet.OpenWithQuota(dir, provider, cfg.CatalogQuotaBytes)
	}
	if err != nil || !retention.DaemonCurrent(catalogLock) {
		stop()
		result.reason = "catalog_unavailable"
		return result, noop, nil
	}
	if cfg.IdentifyObfuscated {
		lib.EnableObfuscatedIdentification()
	}
	result.library = lib
	result.startSchedule(dir, auth)
	if keyErr != nil {
		result.reason = "archive_key_unavailable"
		result.detail = keyErr.Error() // The key loader returns only fixed diagnostics.
	}
	return result, stop, nil
}

// Only the selected NZB is accepted. No search terms, provider settings,
// remote URLs or filesystem paths are taken from the caller.
const nzbReasonHeader = "X-Flodni-NZB-Reason"

func setNZBReason(w http.ResponseWriter, err error) {
	if reason := usenet.RejectionReason(err); reason != "" {
		w.Header().Set(nzbReasonHeader, string(reason))
		if detail := usenet.RejectionDetail(err); detail != "" {
			w.Header().Set("X-Flodni-NZB-Detail", detail)
		}
	}
}

func newNZBHandler(runtime *usenetRuntime) http.HandlerFunc {
	var importing sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if replacementRecovery.Paused() {
			http.Error(w, "TV replacement needs review. Library changes paused until restart.", http.StatusServiceUnavailable)
			return
		}
		if runtime == nil || runtime.library == nil {
			runtime.writeUnavailable(w)
			return
		}
		// Cap memory across uploads and keep probes from crowding out playback.
		if !importing.TryLock() {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "NZB import busy", http.StatusTooManyRequests)
			return
		}
		defer importing.Unlock()
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, usenet.MaxNZBBytes))
		defer clear(data)
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				w.Header().Set(nzbReasonHeader, "nzb_too_large")
				http.Error(w, "NZB too large", http.StatusRequestEntityTooLarge)
			} else {
				w.Header().Set(nzbReasonHeader, "nzb_body_unreadable")
				http.Error(w, "cannot read NZB", http.StatusBadRequest)
			}
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), usenet.AdmissionTimeout)
		defer cancel()
		release, err := runtime.library.Add(ctx, data)
		if err != nil {
			setNZBReason(w, err)
			switch {
			case errors.Is(err, usenet.ErrInvalidNZB):
				http.Error(w, "invalid NZB", http.StatusBadRequest)
			case errors.Is(err, usenet.ErrUnsupported):
				http.Error(w, "unsupported NZB", http.StatusUnprocessableEntity)
			case errors.Is(err, usenet.ErrManifestConflict):
				http.Error(w, "NZB manifest already exists on disk", http.StatusConflict)
			case errors.Is(err, usenet.ErrCatalogFull), errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
				http.Error(w, "NZB storage full", http.StatusInsufficientStorage)
			default:
				switch {
				case errors.Is(err, usenet.ErrProviderTimeout):
					w.Header().Set("X-Flodni-NZB-Failure", "provider_timeout")
				case errors.Is(err, usenet.ErrProviderOther):
					w.Header().Set("X-Flodni-NZB-Failure", "provider_other")
				}
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
					http.Error(w, "NZB import timed out", http.StatusGatewayTimeout)
				} else {
					http.Error(w, "NZB import failed", http.StatusBadGateway)
				}
			}
			return
		}
		writeNZBRelease(w, http.StatusCreated, release)
	}
}

func writeNZBRelease(w http.ResponseWriter, status int, release *usenet.Release) {
	type mediaFile struct {
		Path string `json:"path"`
		Size int64  `json:"size"`
	}
	files := make([]mediaFile, 0, len(release.Files))
	for _, file := range release.Files {
		files = append(files, mediaFile{Path: usenetRootName + "/" + release.ID + "/" + file.Name, Size: file.Size})
	}
	writeJSON(w, status, map[string]any{"id": release.ID, "files": files})
}

// Lookup reads only the loaded catalog. A distinct absence response avoids
// mistaking an older server or disabled Usenet endpoint for a missing release.
func newNZBLookupHandler(runtime *usenetRuntime) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if runtime == nil || runtime.library == nil {
			runtime.writeUnavailable(w)
			return
		}
		id := nzbCheckID(http.MaxBytesReader(w, r.Body, 1024))
		if id == "" {
			http.Error(w, "invalid NZB lookup request", http.StatusBadRequest)
			return
		}
		release := runtime.library.Get(id)
		if release == nil {
			// A partial catalog can prove presence but cannot prove absence.
			status, ok := runtime.library.TryStatus()
			if !ok || !status.UsageKnown || status.Unloaded > 0 || status.Locked > 0 || status.Invalid > 0 || status.Remnants > 0 {
				http.Error(w, "incomplete Usenet catalog", http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]string{"status": "absent"})
			return
		}
		writeNZBRelease(w, http.StatusOK, release)
	}
}

// Decode exactly one id. Decoding to a struct would also accept duplicate
// keys and case-insensitive matches, leaving the choice of release ambiguous.
func nzbCheckID(body io.Reader) string {
	dec := json.NewDecoder(body)
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return ""
	}
	if key, err := dec.Token(); err != nil || key != "id" {
		return ""
	}
	var id string
	if dec.Decode(&id) != nil || !nzbReleaseID.MatchString(id) {
		return ""
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return ""
	}
	if _, err := dec.Token(); err != io.EOF {
		return ""
	}
	return id
}

// A recheck uses the stored selection and only reports availability. Its
// concurrency limit is independent of uploads and ordinary playback.
func newNZBCheckHandler(runtime *usenetRuntime) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if runtime == nil || runtime.library == nil {
			runtime.writeUnavailable(w)
			return
		}
		id := nzbCheckID(http.MaxBytesReader(w, r.Body, 1024))
		if id == "" {
			http.Error(w, "invalid NZB check request", http.StatusBadRequest)
			return
		}
		if runtime.library.Get(id) == nil {
			http.Error(w, "unknown release", http.StatusNotFound)
			return
		}
		if !runtime.checking.TryLock() {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "NZB check busy", http.StatusTooManyRequests)
			return
		}
		defer runtime.checking.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
		defer cancel()
		err := runtime.library.Recheck(ctx, id)
		setNZBReason(w, err)
		switch {
		case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
			http.Error(w, "NZB check timed out", http.StatusGatewayTimeout)
		case errors.Is(err, usenet.ErrUnsupported):
			writeJSON(w, http.StatusOK, map[string]string{"status": "missing"})
		case err != nil:
			http.Error(w, "NZB check failed", http.StatusBadGateway)
		default:
			writeJSON(w, http.StatusOK, map[string]string{"status": "available"})
		}
	}
}
