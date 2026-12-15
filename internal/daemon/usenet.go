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
	"regexp"
	"sync"
	"syscall"
	"time"

	"flodni/internal/apiauth"
	"flodni/internal/usenet"
)

// The mount can serve ordinary files from source. Check both the configured
// paths and the physical paths before creating any state. For a new catalog
// the nearest existing ancestor tells us where MkdirAll would create it.
func outsideUsenetSource(source, target string) bool {
	outside := func(root, path string) bool {
		base, baseErr := filepath.Abs(root)
		name, nameErr := filepath.Abs(path)
		rel, err := filepath.Rel(base, name)
		return baseErr == nil && nameErr == nil && err == nil && !filepath.IsLocal(rel)
	}
	if !outside(source, target) {
		return false
	}
	for {
		if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			break
		}
		target = filepath.Dir(target)
	}
	root, rootErr := filepath.EvalSymlinks(source)
	path, pathErr := filepath.EvalSymlinks(target)
	return rootErr == nil && pathErr == nil && outside(root, path)
}

// Provider credentials stay outside the panel's readable, writable config.
// As with the API tokens, read them only at startup and never log file data.
func loadUsenetProvider(path string) (*usenet.Provider, error) {
	const limit = 16 << 10
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot open FLODNI_USENET_CONFIG")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("FLODNI_USENET_CONFIG must be a regular file accessible only by its owner")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil, errors.New("cannot read FLODNI_USENET_CONFIG within 16 KiB")
	}
	var cfg struct {
		Address  string `json:"address"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid FLODNI_USENET_CONFIG JSON, expected address, username and password")
	}
	return usenet.NewProvider(context.Background(), cfg.Address, cfg.Username, cfg.Password)
}

// auth is the same immutable store used by the control gate. A panel
// configuration update cannot change the gate or enable an open NZB upload.
func startUsenet(path, source, state string, auth *apiauth.Tokens) (*usenet.Library, func(), error) {
	if path == "" {
		return nil, func() {}, nil
	}
	if auth.Mode() != apiauth.ModeScoped && auth.Mode() != apiauth.ModeLegacyToken {
		return nil, nil, errors.New("Usenet requires control API authentication")
	}
	if _, err := os.Lstat(filepath.Join(source, usenetRootName)); !errors.Is(err, os.ErrNotExist) {
		return nil, nil, errors.New("cannot reserve usenet under the mount, check the source directory for a conflicting entry")
	}
	dir := filepath.Join(state, "usenet")
	if !outsideUsenetSource(source, path) || !outsideUsenetSource(source, dir) {
		return nil, nil, errors.New("FLODNI_USENET_CONFIG and the Usenet catalog must be outside the source directory")
	}
	provider, err := loadUsenetProvider(path)
	if err != nil {
		return nil, nil, err
	}
	stop := sync.OnceFunc(func() {
		if err := provider.Close(); err != nil {
			logger.Warn("[Usenet] failed to close provider")
		}
	})
	lib, err := usenet.Open(dir, provider)
	if err != nil {
		stop()
		return nil, nil, errors.New("cannot open Usenet manifests in the state directory")
	}
	return lib, stop, nil
}

// Only the selected NZB is accepted. No search terms, provider settings,
// remote URLs or filesystem paths are taken from the caller.
func newNZBHandler(lib *usenet.Library) http.HandlerFunc {
	var importing sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if lib == nil {
			http.Error(w, "Usenet disabled", http.StatusNotFound)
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
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, "NZB too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "cannot read NZB", http.StatusBadRequest)
			}
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), usenet.AdmissionTimeout)
		defer cancel()
		release, err := lib.Add(ctx, data)
		if err != nil {
			switch {
			case errors.Is(err, usenet.ErrInvalidNZB):
				http.Error(w, "invalid NZB", http.StatusBadRequest)
			case errors.Is(err, usenet.ErrUnsupported):
				http.Error(w, "unsupported NZB", http.StatusUnprocessableEntity)
			case errors.Is(err, usenet.ErrCatalogFull), errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
				http.Error(w, "NZB storage full", http.StatusInsufficientStorage)
			case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
				http.Error(w, "NZB import timed out", http.StatusGatewayTimeout)
			default:
				http.Error(w, "NZB import failed", http.StatusBadGateway)
			}
			return
		}
		type mediaFile struct {
			Path string `json:"path"`
			Size int64  `json:"size"`
		}
		files := make([]mediaFile, 0, len(release.Files))
		for _, file := range release.Files {
			files = append(files, mediaFile{Path: usenetRootName + "/" + release.ID + "/" + file.Name, Size: file.Size})
		}
		writeJSON(w, http.StatusCreated, map[string]any{"id": release.ID, "files": files})
	}
}

var nzbReleaseID = regexp.MustCompile(`^[0-9a-f]{64}$`)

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
func newNZBCheckHandler(lib *usenet.Library) http.HandlerFunc {
	var checking sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if lib == nil {
			http.Error(w, "Usenet disabled", http.StatusNotFound)
			return
		}
		id := nzbCheckID(http.MaxBytesReader(w, r.Body, 1024))
		if id == "" {
			http.Error(w, "invalid NZB check request", http.StatusBadRequest)
			return
		}
		if lib.Get(id) == nil {
			http.Error(w, "unknown release", http.StatusNotFound)
			return
		}
		if !checking.TryLock() {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "NZB check busy", http.StatusTooManyRequests)
			return
		}
		defer checking.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), 120*time.Second)
		defer cancel()
		err := lib.Recheck(ctx, id)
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
