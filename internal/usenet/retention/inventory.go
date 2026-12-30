package retention

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"flodni/internal/usenet"

	"golang.org/x/sys/unix"
)

type offline struct{}

func (offline) Fetch(context.Context, string) (usenet.Article, error) {
	return usenet.Article{}, errUnsafe
}
func (offline) CheckAvailable(context.Context, []string) error { return errUnsafe }

func eachManifest(ctx context.Context, d *os.File, visit func(string, string) error) error {
	remaining := maxCatalogEntries + 2 // Allow both reserved subdirectories alongside a full catalog.
	return eachName(ctx, d, &remaining, func(name string) error {
		if name == stateDir || name == ".scheduled-checks" {
			child, err := subdir(d, name, false)
			if err != nil {
				return err
			}
			return child.Close()
		}
		id, ok := strings.CutSuffix(name, ".json")
		if !ok || !validID(id) {
			return errUnsafe
		}
		return visit(name, id)
	})
}

func activeFiles(ctx context.Context, d *os.File) (map[string]stamp, int64, error) {
	manifests := make(map[string]stamp)
	var total int64
	err := eachManifest(ctx, d, func(name, id string) error {
		_, s, err := readFile(d, name, usenet.MaxNZBBytes)
		if err != nil || len(manifests) >= maxCatalogEntries || s.Size > usenet.MaxCatalogQuotaBytes-total {
			return errUnsafe
		}
		manifests[id] = s
		total += s.Size
		return nil
	})
	return manifests, total, err
}

// The loader can create missing directories. Pass an already open directory,
// so a missing source can never turn into a newly initialized empty catalog.
func loadCatalog(ctx context.Context, d *os.File, quota int64, key []byte) (map[string]stamp, *usenet.Library, error) {
	manifests, total, err := activeFiles(ctx, d)
	if err != nil {
		return nil, nil, err
	}
	lib, err := usenet.OpenWithArchiveKey(pinned(d), offline{}, quota, key)
	if err != nil {
		return nil, nil, errUnsafe
	}
	s := lib.Status()
	if !s.UsageKnown || s.UsedBytes != total || s.Releases != int64(len(manifests)) ||
		s.Unloaded != 0 || s.Remnants != 0 || s.Locked != 0 || s.Invalid != 0 {
		return nil, nil, errUnsafe
	}
	return manifests, lib, nil
}

// Before committing a batch, check the complete name set and metadata
// again, including linked releases. Each move also rehashes its source.
func unchangedCatalog(ctx context.Context, d *os.File, known map[string]stamp) bool {
	count := 0
	err := eachManifest(ctx, d, func(name, id string) error {
		was, present := known[id]
		current, err := metadata(d, name, usenet.MaxNZBBytes)
		was.Digest = ""
		if !present || err != nil || was != current {
			return errUnsafe
		}
		count++
		return nil
	})
	return err == nil && count == len(known)
}

// Bridge owns job semantics. Accept exactly the two empty journal shapes.
// Any populated job object vetoes the entire batch, even completed jobs.
func journal(d *os.File, companion bool) (stamp, bool, error) {
	name := "usenet.json"
	if companion {
		name = "usenet-manifests.json"
	}
	data, s, err := readFile(d, name, 16<<20)
	if companion && errors.Is(err, os.ErrNotExist) {
		return stamp{}, false, nil
	}
	if err != nil || !utf8.Valid(data) {
		return stamp{}, false, errUnsafe
	}
	var buf bytes.Buffer
	if json.Compact(&buf, data) != nil {
		return stamp{}, false, errUnsafe
	}
	body := buf.String()
	if companion {
		switch {
		case strings.HasPrefix(body, `{"version":1,"jobs":`):
			body = strings.TrimSuffix(strings.TrimPrefix(body, `{"version":1,"jobs":`), "}")
		case strings.HasPrefix(body, `{"jobs":`) && strings.HasSuffix(body, `,"version":1}`):
			body = strings.TrimSuffix(strings.TrimPrefix(body, `{"jobs":`), `,"version":1}`)
		default:
			return stamp{}, false, errUnsafe
		}
	}
	if body == "{}" {
		return s, false, nil
	}
	var jobs map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &jobs) != nil || len(jobs) == 0 {
		return stamp{}, false, errUnsafe
	}
	for _, job := range jobs {
		if len(job) == 0 || job[0] != '{' {
			return stamp{}, false, errUnsafe
		}
	}
	return s, true, nil
}

type references struct {
	Roots        [3]identity
	Journals     [2]stamp
	Links        [2][32]byte
	LibraryCount int
	Busy         bool
	IDs          map[string]bool
}

func distinctRoots(catalog identity, roots [3]identity) bool {
	for i, id := range roots {
		if id == catalog {
			return false
		}
		for _, other := range roots[:i] {
			if id == other {
				return false
			}
		}
	}
	return true
}

// Only the requested restore contributes a pending release to the snapshot.
// Other linked holds are validated on demand, then discarded.
type lookup func(id string) (release *usenet.Release, count bool)

func scanReferences(ctx context.Context, o Options, catalog identity, find lookup) (references, error) {
	refs := references{IDs: make(map[string]bool)}
	var roots [3]*os.File
	for i, path := range []string{o.Library, o.Staging, o.Bridge} {
		d, err := openDirectory(nil, path)
		if err != nil {
			return references{}, errUnsafe
		}
		defer func() { _ = d.Close() }()
		roots[i] = d
		refs.Roots[i], err = fileID(d)
		if err != nil {
			return references{}, errUnsafe
		}
	}
	if !distinctRoots(catalog, refs.Roots) {
		return references{}, errUnsafe
	}
	bridge := roots[2]
	st, err := bridge.Stat()
	if err != nil || st.Mode() != os.ModeDir|0700 {
		return references{}, errUnsafe
	}
	for j := range refs.Journals {
		s, busy, err := journal(bridge, j == 1)
		if err != nil {
			return references{}, errUnsafe
		}
		refs.Journals[j] = s
		refs.Busy = refs.Busy || busy
	}
	targetBytes := 64 << 20
	heldLibraryLink := false
	for i, d := range roots[:2] {
		resolve := find
		if i == 0 && o.Mode == "rebind" {
			// A restored library may refer only to held releases. Require
			// an exact filename match in reference(), without counting
			// those files as active or raising the mass-loss baseline.
			resolve = func(id string) (*usenet.Release, bool) {
				release, count := find(id)
				if release != nil && !count {
					heldLibraryLink = true
				}
				return release, count
			}
		}
		refs.Links[i], err = walkLinks(ctx, d, o.TargetPrefix, refs.IDs, resolve, &targetBytes)
		if err != nil {
			return references{}, errUnsafe
		}
		if i == 0 {
			refs.LibraryCount = len(refs.IDs)
		}
	}
	for _, d := range roots {
		if !current(nil, d) {
			return references{}, errUnsafe
		}
	}
	if refs.LibraryCount == 0 && !heldLibraryLink {
		return references{}, errUnsafe
	}
	return refs, nil
}

// Walk hidden entries too. Never resolve a virtual path or follow a link.
// Hash paths and targets to detect even changes that keep the same ID set.
func walkLinks(ctx context.Context, d *os.File, prefix string, refs map[string]bool, find lookup, targetBytes *int) ([32]byte, error) {
	hash := sha256.New()
	remaining := 500_000
	var buf [4096]byte
	var walk func(*os.File, string, int) error
	walk = func(parent *os.File, path string, depth int) error {
		return eachName(ctx, parent, &remaining, func(name string) error {
			if depth > 32 {
				return errUnsafe
			}
			// O_PATH|O_NOFOLLOW pins the link itself. openAt refuses nested mounts,
			// even bind mounts on the same filesystem. No target is ever opened.
			child, err := openAt(parent, name, unix.O_PATH|unix.O_NOFOLLOW)
			if err != nil {
				return err
			}
			defer func() { _ = child.Close() }()
			info, err := child.Stat()
			if err != nil {
				return err
			}
			switch {
			case info.IsDir():
				return walk(child, filepath.Join(path, name), depth+1)
			case info.Mode().IsRegular():
				return nil
			case info.Mode()&os.ModeSymlink == 0:
				return errUnsafe
			}
			n, err := unix.Readlinkat(int(child.Fd()), "", buf[:])
			if err != nil || n <= 0 || n >= len(buf) || n > *targetBytes {
				return errUnsafe
			}
			*targetBytes -= n
			target := string(buf[:n])
			id, err := reference(path, target, prefix, find)
			if err != nil {
				return err
			}
			if id != "" {
				refs[id] = true
			}
			_, _ = fmt.Fprintf(hash, "%s/%s\x00%s\x00", path, name, target)
			return nil
		})
	}
	err := walk(d, d.Name(), 1)
	return [32]byte(hash.Sum(nil)), err
}

func videoSibling(target string) bool {
	parts := strings.Split(target, "/")
	if !(len(parts) == 2 && parts[0] == "movies" || len(parts) == 4 && parts[0] == "tv") {
		return false
	}
	base := parts[len(parts)-1]
	ext := filepath.Ext(base)
	if len(ext) == len(base) {
		return false
	}
	switch strings.ToLower(ext) {
	case ".mkv", ".mp4", ".avi", ".mov", ".m4v":
		return true
	}
	return false
}

func reference(parent, target, prefix string, find lookup) (string, error) {
	if strings.IndexFunc(target, unicode.IsControl) >= 0 || !utf8.ValidString(target) || filepath.Clean(target) != target || strings.ContainsRune(target, '\\') {
		return "", errUnsafe
	}
	absolute := filepath.IsAbs(target)
	if !absolute {
		full := filepath.Join(parent, target)
		rel, err := filepath.Rel(parent, full)
		if err != nil || rel != target {
			return "", errUnsafe
		}
		target = full
	}
	suffix, ok := strings.CutPrefix(target, prefix+"/")
	if !ok {
		// Only an absolute sibling in the same virtual mount can be a
		// non-Usenet release. An alias or indirect library link is ambiguous.
		other, sibling := strings.CutPrefix(target, filepath.Dir(prefix)+"/")
		if !absolute || !sibling || !videoSibling(other) {
			return "", errUnsafe
		}
		return "", nil
	}
	id, name, ok := strings.Cut(suffix, "/")
	if !ok || !validID(id) {
		return "", errUnsafe
	}
	rel, count := find(id)
	if rel != nil {
		for _, file := range rel.Files {
			if file.Name == name {
				if !count {
					return "", nil
				}
				return id, nil
			}
		}
	}
	return "", errUnsafe
}
