package usenet

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"slices"
	"sync"
)

// Keep one layout for each supported viewer and two maintenance users.
// Each manifest is independently capped at MaxNZBBytes and maxSegments.
const (
	manifestCacheEntries = 12
	manifestLoadSlots    = 2
)

type manifestCache struct {
	mu      sync.Mutex
	recent  []*manifestLoad // Most recently used first.
	loading map[*Release]*manifestLoad
	slots   chan struct{}
}

type manifestLoad struct {
	release *Release
	done    chan struct{}
	files   []*File
	err     error
}

func newManifestCache() manifestCache {
	return manifestCache{
		loading: make(map[*Release]*manifestLoad),
		slots:   make(chan struct{}, manifestLoadSlots),
	}
}

// Caller holds mu. At this size a short scan avoids a second index.
func (c *manifestCache) find(r *Release) []*File {
	for i, entry := range c.recent {
		if entry.release == r {
			copy(c.recent[1:i+1], c.recent[:i])
			c.recent[0] = entry
			return entry.files
		}
	}
	return nil
}

// Prefetch runs under a reader lock. A miss must never wait for disk I/O.
func (l *Library) cachedFile(f *File) *File {
	if f.release == nil || len(f.spans) != 0 {
		return f
	}
	c := &l.manifests
	c.mu.Lock()
	defer c.mu.Unlock()
	if files := c.find(f.release); files != nil {
		return files[f.ordinal]
	}
	return nil
}

// PreparePlayback verifies the persisted envelope for each new open, even on
// cache hits. Retain the returned immutable file for this handle's lifetime,
// so eviction or a failed later open cannot interrupt an existing reader.
func (l *Library) PreparePlayback(ctx context.Context, f *File) (*File, error) {
	return l.resolveFile(ctx, f, true)
}

func (l *Library) resolveFile(ctx context.Context, f *File, refresh bool) (*File, error) {
	if f == nil || (f.release == nil && len(f.spans) == 0) {
		return nil, os.ErrInvalid
	}
	if f.release == nil || !refresh && len(f.spans) != 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return f, nil
	}
	r := f.release
	c := &l.manifests
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c.mu.Lock()
		cached := c.find(r)
		if cached != nil && !refresh {
			c.mu.Unlock()
			return cached[f.ordinal], nil
		}
		if active := c.loading[r]; active != nil {
			c.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-active.done:
			}
			// A canceled loader must not cancel an independent reader.
			// An open can arrive after this load read the manifest. Reuse
			// the decoded layout, but verify the bytes for this open.
			if active.canceled() || refresh && active.err == nil {
				continue
			}
			return active.result(ctx, f.ordinal)
		}
		load := &manifestLoad{release: r, done: make(chan struct{})}
		c.loading[r] = load
		c.mu.Unlock()

		load.files, load.err = l.reopen(ctx, r, cached)
		c.finish(load)
		return load.result(ctx, f.ordinal)
	}
}

// A failed identity check evicts stale details. An interrupted open conveys
// nothing about the identity and must not evict another viewer's hot layout.
func (c *manifestCache) finish(load *manifestLoad) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer close(load.done)
	delete(c.loading, load.release)
	if load.canceled() {
		return
	}
	if c.find(load.release) != nil {
		c.recent = slices.Delete(c.recent, 0, 1)
	}
	if load.err != nil {
		return
	}
	if len(c.recent) == manifestCacheEntries {
		c.recent = c.recent[:manifestCacheEntries-1]
	}
	c.recent = slices.Insert(c.recent, 0, load)
}

func (load *manifestLoad) canceled() bool {
	return errors.Is(load.err, context.Canceled) || errors.Is(load.err, context.DeadlineExceeded)
}

func (load *manifestLoad) result(ctx context.Context, ordinal int) (*File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if load.err != nil {
		return nil, load.err
	}
	return load.files[ordinal], nil
}

// A sealed release ID describes the layout alone. Compare the digest of the
// exact original bytes before reusing a decoded layout or decrypting a key.
// Rechecks use the same I/O budget without evicting any active viewers.
func (l *Library) reopen(ctx context.Context, r *Release, cached []*File) ([]*File, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case l.manifests.slots <- struct{}{}:
		defer func() { <-l.manifests.slots }()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(l.dir)
	if err != nil {
		return nil, os.ErrNotExist
	}
	defer func() { _ = root.Close() }()
	d, err := root.Stat(".")
	if err != nil || !os.SameFile(d, l.dirInfo) || d.Mode().Perm()&0022 != 0 {
		return nil, os.ErrNotExist
	}
	name := r.ID + ".json"
	info, err := root.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > MaxNZBBytes {
		return nil, os.ErrNotExist
	}
	data, err := readManifest(root, name, info)
	if err != nil || sha256.Sum256(data) != r.digest {
		return nil, os.ErrNotExist
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if cached != nil {
		return cached, nil
	}
	files, err := decodeManifest(r.ID, data, r.digest, l.archiveSeal)
	if err != nil || len(files) != len(r.Files) {
		return nil, os.ErrNotExist
	}
	for i, f := range files {
		f.release, f.ordinal = r, i
		f.windowKeys = r.Files[i].windowKeys
	}
	return files, ctx.Err()
}
