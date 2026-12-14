package daemon

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	subtitlePlanDiskLayout = "v2"
	subtitlePlanDiskQuota  = 256 << 20
)

// Inventory is owned by the disk worker. The atomic snapshot lets scrapes read
// the last complete accounting without a filesystem walk or worker round trip.
type subtitlePlanInventory struct {
	unit    int64
	entries map[string]int64
	stats   subtitlePlanDiskStats
}

type subtitlePlanDiskStats struct {
	ready   bool
	unit    int64
	bytes   int64
	legacy  int64
	sharded int64
}

func (i *subtitlePlanInventory) set(name string, size int64) {
	old, exists := i.entries[name]
	i.stats.bytes += size - old
	if size > 0 {
		i.entries[name] = size
	} else {
		delete(i.entries, name)
	}
	delta := int64(0)
	if !exists && size > 0 {
		delta = 1
	} else if exists && size == 0 {
		delta = -1
	}
	switch {
	case strings.HasPrefix(name, subtitlePlanDiskLayout+"/"):
		i.stats.sharded += delta
	case name != subtitlePlanDiskStage:
		i.stats.legacy += delta
	}
}

func (i *subtitlePlanInventory) charge(info os.FileInfo) int64 {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if ok {
		return max(i.unit, stat.Blocks*512)
	}
	// An upper bound for file contents still applies if block data is unavailable.
	return max(i.unit, (info.Size()+i.unit-1)/i.unit*i.unit)
}

func subtitlePlanBlockBytes(root *os.Root) (int64, error) {
	file, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer func() { _ = file.Close() }()
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return 0, err
	}
	unit := max(stat.Bsize, stat.Frsize, subtitlePlanDiskRecordLimit)
	return unit, nil
}

func validSubtitlePlanName(name string, size int) bool {
	if len(name) != size {
		return false
	}
	b, err := hex.DecodeString(name)
	return err == nil && hex.EncodeToString(b) == name
}

func eachSubtitlePlanEntry(ctx context.Context, root *os.Root, visit func(os.DirEntry) error) error {
	file, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	for ctx.Err() == nil {
		entries, err := file.ReadDir(256)
		for _, entry := range entries {
			if ctx.Err() != nil {
				break
			}
			if err := visit(entry); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (i *subtitlePlanInventory) account(root *os.Root, entry os.DirEntry, path string) error {
	info, err := root.Lstat(entry.Name())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		i.set(path, i.charge(info))
	}
	return nil
}

func (d *subtitlePlanDisk) scanInventory() error {
	unit, err := subtitlePlanBlockBytes(d.root)
	if err != nil {
		return err
	}
	inventory := &subtitlePlanInventory{unit: unit, entries: make(map[string]int64)}
	if err := eachSubtitlePlanEntry(d.ctx, d.root, func(entry os.DirEntry) error {
		if !validSubtitlePlanName(entry.Name(), 4) {
			return nil
		}
		return inventory.account(d.root, entry, entry.Name())
	}); err != nil {
		return err
	}
	v2, err := openSubtitlePlanDir(d.root, subtitlePlanDiskLayout, false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if v2 != nil {
		defer func() { _ = v2.Close() }()
		if err := eachSubtitlePlanEntry(d.ctx, v2, func(entry os.DirEntry) error {
			prefix := entry.Name()
			if !validSubtitlePlanName(prefix, 2) {
				return nil
			}
			shard, err := openSubtitlePlanDir(v2, prefix, false)
			if err != nil {
				return err
			}
			defer func() { _ = shard.Close() }()
			return eachSubtitlePlanEntry(d.ctx, shard, func(record os.DirEntry) error {
				name := record.Name()
				if !strings.HasPrefix(name, prefix) || !validSubtitlePlanName(name, 64) {
					return nil
				}
				return inventory.account(shard, record, filepath.Join(subtitlePlanDiskLayout, prefix, name))
			})
		}); err != nil {
			return err
		}
	}
	inventory.stats.ready = true
	d.inventory = inventory
	d.publishInventory()
	return nil
}

func (d *subtitlePlanDisk) publishInventory() {
	// Copy the worker's mutable state before exposing it to readers.
	snapshot := d.inventory.stats
	snapshot.unit = d.inventory.unit
	d.stats.Store(&snapshot)
}

func (d *subtitlePlanDisk) storageStats() subtitlePlanDiskStats {
	if d != nil {
		if stats := d.stats.Load(); stats != nil {
			return *stats
		}
	}
	return subtitlePlanDiskStats{}
}

// Check both limits before asking peers for data. The writer reserves
// space again at publication because an intervening import can use it.
func subtitlePassStorageReady() bool {
	if app == nil {
		return false
	}
	mount := app.subtitlePlanMount.Load()
	if mount == nil || mount.disk == nil {
		return false
	}
	disk := mount.disk
	stats := disk.storageStats()
	return stats.ready && stats.unit > 0 && stats.unit <= disk.quota-stats.bytes && disk.guard.CanPrepare()
}
