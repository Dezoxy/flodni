package usenet

import (
	"crypto/rand"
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
	DefaultCatalogQuotaBytes = 128 << 20
	MaxCatalogQuotaBytes     = 512 << 20
)

type CatalogStatus struct {
	Releases   int64 `json:"releases"`
	Invalid    int64 `json:"invalid"`
	Unloaded   int64 `json:"unloaded"`
	Remnants   int64 `json:"remnants"`
	UsedBytes  int64 `json:"used_bytes"`
	LimitBytes int64 `json:"limit_bytes"`
	UsageKnown bool  `json:"usage_known"`
}

func (l *Library) Status() CatalogStatus {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return CatalogStatus{
		Releases: int64(len(l.releases)), Invalid: l.invalid, Unloaded: l.unloaded, Remnants: l.remnants,
		UsedBytes: l.used, LimitBytes: l.limit, UsageKnown: l.usageKnown,
	}
}

func Open(dir string, source Fetcher) (*Library, error) {
	return OpenWithQuota(dir, source, DefaultCatalogQuotaBytes)
}

func OpenWithQuota(dir string, source Fetcher, maxBytes int64) (*Library, error) {
	return openCatalog(dir, source, maxBytes, MaxCatalogQuotaBytes)
}

func openCatalog(dir string, source Fetcher, maxBytes, loadLimit int64) (*Library, error) {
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
		limit: maxBytes, usageKnown: true,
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
	files := readManifest(root, name, id, st)
	if files == nil {
		l.invalid++
		return 0
	}
	l.publish(id, files)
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

func readManifest(root *os.Root, name, id string, entry os.FileInfo) []*File {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !os.SameFile(info, entry) || info.Size() != entry.Size() || info.Mode() != entry.Mode() {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxNZBBytes+1))
	if err != nil || int64(len(data)) != info.Size() || manifestID(data) != id {
		return nil
	}
	var records []record
	if json.Unmarshal(data, &records) != nil || !validRecords(records) {
		return nil
	}
	return mediaFiles(records)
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
