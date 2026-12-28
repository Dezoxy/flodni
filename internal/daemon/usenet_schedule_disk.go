package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// A directory outside the manifest and .nzb- temporary name patterns.
// Only a newly created directory may initialize an empty history.
const (
	scheduleDir        = ".scheduled-checks"
	scheduleFile       = "attempts"
	maxScheduleHistory = 512
)

type checkLedger struct {
	root     *os.Root
	lock     *os.File
	previous []byte
	attempts map[string]int64
	latest   int64
}

func trustedScheduleDir(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uint32(os.Geteuid()) && info.IsDir() && info.Mode().Perm()&0022 == 0
}

func (l *checkLedger) open(dir string, now time.Time) bool {
	before, err := os.Lstat(dir)
	if err != nil || !trustedScheduleDir(before) {
		return false
	}
	parent, err := os.OpenRoot(dir)
	if err != nil {
		return false
	}
	defer func() { _ = parent.Close() }()
	info, err := parent.Stat(".")
	if err != nil || !os.SameFile(info, before) || !trustedScheduleDir(info) {
		return false
	}
	err = parent.Mkdir(scheduleDir, 0700)
	fresh := err == nil
	if !fresh && !errors.Is(err, os.ErrExist) {
		return false
	}
	if fresh {
		d, err := parent.Open(".")
		if err != nil {
			return false
		}
		defer func() { _ = d.Close() }()
		if d.Sync() != nil {
			return false
		}
	}
	info, err = parent.Lstat(scheduleDir)
	if err != nil || !trustedScheduleDir(info) || info.Mode().Perm() != 0700 {
		return false
	}
	l.root, err = parent.OpenRoot(scheduleDir)
	if err != nil {
		return false
	}
	l.lock, err = l.root.Open(".")
	if err != nil || syscall.Flock(int(l.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return false
	}
	current, err := l.lock.Stat()
	if err != nil || !os.SameFile(info, current) {
		return false
	}
	if _, err := l.root.Lstat(scheduleFile + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	if fresh {
		l.attempts = make(map[string]int64)
		return l.write()
	}
	raw, ok := l.read()
	if !ok || json.Unmarshal(raw, &l.attempts) != nil || l.attempts == nil || len(l.attempts) > maxScheduleHistory {
		return false
	}
	canonical, err := json.Marshal(l.attempts)
	if err != nil || !bytes.Equal(raw, canonical) {
		return false
	}
	stamps := make([]int64, 0, len(l.attempts))
	for id, at := range l.attempts {
		if !nzbReleaseID.MatchString(id) || at <= 0 || at > now.UnixNano() {
			return false
		}
		stamps = append(stamps, at)
	}
	slices.Sort(stamps)
	for _, at := range stamps {
		if l.latest != 0 && at-l.latest < int64(time.Hour) {
			return false
		}
		l.latest = at
	}
	l.previous = raw
	return true
}

func (l *checkLedger) close() {
	if l.lock != nil {
		_ = l.lock.Close()
		l.lock = nil
	}
	if l.root != nil {
		_ = l.root.Close()
		l.root = nil
	}
}

// Pin the original catalog child and compare exact bytes on every update.
// Missing history is distinct from an initialized empty history.
func (l *checkLedger) read() ([]byte, bool) {
	dir, err := os.Lstat(l.root.Name())
	if err != nil || !trustedScheduleDir(dir) || dir.Mode().Perm() != 0700 {
		return nil, false
	}
	parent, err := os.Lstat(filepath.Dir(l.root.Name()))
	if err != nil || !trustedScheduleDir(parent) {
		return nil, false
	}
	pinned, err := l.lock.Stat()
	if err != nil || !os.SameFile(dir, pinned) {
		return nil, false
	}
	before, err := l.root.Lstat(scheduleFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true
	}
	if err != nil || before.Mode() != 0600 {
		return nil, false
	}
	f, err := l.root.OpenFile(scheduleFile, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	const limit = 48 << 10
	if err != nil || !os.SameFile(before, info) || info.Mode() != 0600 || info.Size() <= 0 || info.Size() > limit {
		return nil, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 || st.Uid != uint32(os.Geteuid()) {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	return data, err == nil && int64(len(data)) == info.Size()
}

func (l *checkLedger) current() bool {
	old, ok := l.read()
	return ok && bytes.Equal(old, l.previous)
}

func (l *checkLedger) write() bool {
	if !l.current() {
		return false
	}
	data, err := json.Marshal(l.attempts)
	if err != nil {
		return false
	}
	const tmp = scheduleFile + ".tmp"
	f, err := l.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false
	}
	_, err = f.Write(data)
	synced := err == nil && f.Sync() == nil
	if f.Close() != nil || !synced {
		return false
	}
	if !l.current() || l.root.Rename(tmp, scheduleFile) != nil || l.lock.Sync() != nil {
		return false
	}
	saved, ok := l.read()
	if !ok || !bytes.Equal(data, saved) {
		return false
	}
	l.previous = data
	return true
}

func (l *checkLedger) reserve(id string, at int64) bool {
	if len(l.attempts) == maxScheduleHistory && l.attempts[id] == 0 {
		var oldest string
		for k, stamp := range l.attempts {
			if oldest == "" || stamp < l.attempts[oldest] {
				oldest = k
			}
		}
		if at-l.attempts[oldest] < int64(6*time.Hour) {
			return false
		}
		delete(l.attempts, oldest)
	}
	l.attempts[id] = at
	l.latest = at
	return l.write()
}
