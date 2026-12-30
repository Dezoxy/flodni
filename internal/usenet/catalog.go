package usenet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"syscall"
)

const (
	DefaultCatalogQuotaBytes       = 128 << 20
	MaxCatalogQuotaBytes     int64 = 2 << 30
)

// ErrInvalidArchiveKey identifies a supplied key that cannot be used to seal a catalog.
var ErrInvalidArchiveKey = errors.New("invalid Usenet archive key")

type CatalogStatus struct {
	Releases   int64 `json:"releases"`
	Invalid    int64 `json:"invalid"`
	Locked     int64 `json:"locked,omitempty"`
	Unloaded   int64 `json:"unloaded"`
	Remnants   int64 `json:"remnants"`
	UsedBytes  int64 `json:"used_bytes"`
	LimitBytes int64 `json:"limit_bytes"`
	UsageKnown bool  `json:"usage_known"`
}

func (l *Library) Status() CatalogStatus {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.statusLocked()
}

// TryStatus skips a busy catalog. A commit can hold the write lock through
// the manifest sync, which a passive observer must not wait for.
func (l *Library) TryStatus() (CatalogStatus, bool) {
	if !l.mu.TryRLock() {
		return CatalogStatus{}, false
	}
	defer l.mu.RUnlock()
	return l.statusLocked(), true
}

func (l *Library) statusLocked() CatalogStatus {
	return CatalogStatus{
		Releases: int64(len(l.releases)), Invalid: l.invalid, Locked: l.locked, Unloaded: l.unloaded, Remnants: l.remnants,
		UsedBytes: l.used, LimitBytes: l.limit, UsageKnown: l.usageKnown,
	}
}

func Open(dir string, source Fetcher) (*Library, error) {
	return OpenWithQuota(dir, source, DefaultCatalogQuotaBytes)
}

func OpenWithQuota(dir string, source Fetcher, maxBytes int64) (*Library, error) {
	return openCatalog(dir, source, maxBytes, MaxCatalogQuotaBytes)
}

// OpenWithArchiveKey loads a catalog with an optional 32-byte archive key.
// A nil key keeps clear releases available and leaves sealed releases locked.
func OpenWithArchiveKey(dir string, source Fetcher, maxBytes int64, key []byte) (*Library, error) {
	var seal cipher.AEAD
	if key != nil {
		var zero [32]byte
		if len(key) != len(zero) || subtle.ConstantTimeCompare(key, zero[:]) == 1 {
			return nil, ErrInvalidArchiveKey
		}
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, ErrInvalidArchiveKey
		}
		seal, err = cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, errors.New("could not initialize Usenet archive key")
		}
	}
	return openCatalogWithSeal(dir, source, maxBytes, MaxCatalogQuotaBytes, seal)
}

// ArchiveKeyReady is false when a key is absent or startup found a locked
// envelope. Existing readable releases remain published in either case.
func (l *Library) ArchiveKeyReady() bool { return l.archiveSeal != nil && l.locked == 0 }

func openCatalog(dir string, source Fetcher, maxBytes, loadLimit int64) (*Library, error) {
	return openCatalogWithSeal(dir, source, maxBytes, loadLimit, nil)
}

func openCatalogWithSeal(dir string, source Fetcher, maxBytes, loadLimit int64, seal cipher.AEAD) (*Library, error) {
	if source == nil {
		return nil, errors.New("missing Usenet source")
	}
	if maxBytes <= 0 || maxBytes > MaxCatalogQuotaBytes {
		return nil, errors.New("Usenet catalog quota outside allowed range")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create manifest directory: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open manifest directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	d, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = d.Close() }()
	info, err := d.Stat()
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, errors.New("Usenet catalog directory must not be writable by group or others")
	}
	l := &Library{
		dir: dir, dirInfo: info, source: source, releases: make(map[string]*Release),
		limit: maxBytes, usageKnown: true, archiveSeal: seal, manifests: newManifestCache(),
	}
	var loaded int64
	for {
		entries, err := d.ReadDir(128)
		for _, entry := range entries {
			loaded += l.loadEntry(root, entry.Name(), loadLimit-loaded)
		}
		if errors.Is(err, io.EOF) {
			return l, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list manifests: %w", err)
		}
	}
}

func (l *Library) loadEntry(root *os.Root, name string, remaining int64) int64 {
	id, manifest := strings.CutSuffix(name, ".json")
	remnant := isManifestRemnant(name)
	if !manifest && !remnant {
		return 0
	}
	if remnant {
		l.remnants++
	}
	st, err := root.Lstat(name)
	if err != nil {
		l.usageKnown = false
		if manifest {
			l.invalid++
		}
		return 0
	}
	if st.Mode().IsRegular() {
		l.used += min(st.Size(), math.MaxInt64-l.used)
	}
	if remnant {
		return 0
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 || st.Size() > MaxNZBBytes {
		l.invalid++
		return 0
	}
	if st.Size() > remaining {
		l.unloaded++ // Neither opened nor verified.
		return 0
	}
	data, err := readManifest(root, name, st)
	if err != nil {
		l.invalid++
		return 0
	}
	digest := sha256.Sum256(data)
	files, err := decodeManifest(id, data, digest, l.archiveSeal)
	switch {
	case errors.Is(err, errLockedManifest):
		l.locked++
	case err != nil:
		l.invalid++
		return 0
	default:
		l.publish(id, files, digest)
	}
	return st.Size()
}

func isManifestRemnant(name string) bool {
	suffix, ok := strings.CutPrefix(name, ".nzb-")
	if !ok || len(suffix) < 26 {
		return false
	}
	for _, c := range suffix {
		if (c < 'A' || c > 'Z') && (c < '2' || c > '7') {
			return false
		}
	}
	return true
}

func readManifest(root *os.Root, name string, entry os.FileInfo) ([]byte, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, ErrInvalidNZB
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, entry) || info.Size() != entry.Size() || info.Mode() != entry.Mode() {
		return nil, ErrInvalidNZB
	}
	// One bounded allocation per manifest. Read an extra byte to detect growth.
	data := make([]byte, info.Size()+1)
	n, err := io.ReadFull(f, data)
	if int64(n) != info.Size() || err != io.ErrUnexpectedEOF {
		return nil, ErrInvalidNZB
	}
	return data[:n], nil
}

func decodeManifest(id string, data []byte, digest [32]byte, seal cipher.AEAD) ([]*File, error) {
	if len(data) > 0 && data[0] == '{' {
		records, key, err := sealedRecords(data, id, seal)
		if err != nil {
			return nil, err
		}
		return mediaFiles(records, key), nil
	}
	var records []record
	if hex.EncodeToString(digest[:]) != id || json.Unmarshal(data, &records) != nil || !validRecords(records) {
		return nil, ErrInvalidNZB
	}
	return mediaFiles(records, nil), nil
}

// Publish complete files with an exclusive hard link. A corrupt manifest,
// symlink or partial external write at the destination is never replaced.
func (l *Library) writeManifest(name string, data []byte) error {
	root, err := os.OpenRoot(l.dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	info, err := d.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, l.dirInfo) || info.Mode().Perm()&0o022 != 0 {
		return errors.New("Usenet catalog directory changed")
	}
	tmpName := ".nzb-" + rand.Text()
	tmp, err := root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(tmpName) }()
	defer func() { _ = tmp.Close() }()
	if _, err := tmp.Write(data); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := root.Link(tmpName, name); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrManifestConflict
		}
		return err
	}
	_ = root.Remove(tmpName) // The final link is already published.
	_ = d.Sync()             // Best effort, as for atomicfile.WriteFile.
	return nil
}
