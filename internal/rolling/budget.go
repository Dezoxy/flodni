package rolling

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	budgetDir     = ".rolling-budget"
	budgetNew     = ".rolling-new"
	budgetWitness = ".rolling-initialized"
	budgetName    = "writes"
	budgetTmp     = budgetName + ".tmp"
	DailyBytes    = 16 << 30
	floorBytes    = 100 << 30
)

var errUnsafe = errors.New("rolling store directory or write history unavailable")

// Keep the full oldest hour until its last byte is at least 24 hours old.
// InFlight is durable before payload IO. After a crash charge it at restart,
// since the process could have stalled across an hour boundary during IO.
type budget struct {
	Last     int64
	InFlight int64
	Hours    [25]int64
}

func currentHour() int64 { return time.Now().Unix() / 3600 }

func (b budget) used(hour int64) int64 {
	var total int64
	for i, n := range b.Hours {
		age := (b.Last - int64(i)) % 25
		if hour-b.Last+age <= 24 {
			total += n
		}
	}
	return total
}

func (b *budget) charge(hour, n int64) {
	hour = max(hour, b.Last)
	for h := max(b.Last+1, hour-24); h <= hour; h++ {
		b.Hours[h%25] = 0
	}
	b.Last = hour
	b.Hours[hour%25] += n
}

func (b budget) encode() []byte {
	data, _ := binary.Append([]byte("FLR1"), binary.LittleEndian, b)
	return binary.LittleEndian.AppendUint32(data, crc32.ChecksumIEEE(data))
}

func decodeBudget(data []byte, hour int64) (budget, bool) {
	var b budget
	if len(data) != binary.Size(b)+8 {
		return b, false
	}
	if _, err := binary.Decode(data[4:], binary.LittleEndian, &b); err != nil || !bytes.Equal(b.encode(), data) ||
		b.Last < 25 || b.Last > hour || b.InFlight < 0 || b.InFlight > chunkBytes {
		return b, false
	}
	total := b.InFlight
	for _, n := range b.Hours {
		if n < 0 || n > DailyBytes-total {
			return b, false
		}
		total += n
	}
	b.charge(hour, b.InFlight)
	b.InFlight = 0
	return b, true
}

type disk struct {
	dir, history, witness *os.File
	previous              []byte
}

func openAt(parent int, name string, flags, mode int) (*os.File, error) {
	resolve := uint64(unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_BENEATH | unix.RESOLVE_NO_XDEV)
	fd, err := unix.Openat2(parent, name, &unix.OpenHow{Flags: uint64(flags | unix.O_CLOEXEC), Mode: uint64(mode), Resolve: resolve})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "rolling store"), nil
}

func private(f *os.File, mode uint32) bool {
	var st unix.Stat_t
	return unix.Fstat(int(f.Fd()), &st) == nil && st.Mode == mode && st.Uid == uint32(os.Geteuid()) &&
		(mode&unix.S_IFDIR != 0 || st.Nlink == 1)
}

func (d *disk) open(dir *os.File) (budget, error) {
	var b budget
	var err error
	d.dir, err = openAt(int(dir.Fd()), ".", unix.O_DIRECTORY, 0)
	if err != nil || !private(d.dir, unix.S_IFDIR|0700) {
		return b, errUnsafe
	}
	fd := int(d.dir.Fd())
	if unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB) != nil {
		return b, errUnsafe
	}
	probe, err := d.anonymous()
	if err != nil || probe.Close() != nil {
		return b, errUnsafe
	}
	d.history, err = openAt(fd, budgetDir, unix.O_DIRECTORY, 0)
	fresh := errors.Is(err, unix.ENOENT)
	if err != nil && !fresh {
		return b, errUnsafe
	}
	marker := budgetWitness
	if fresh {
		marker = budgetNew
	}
	d.witness, err = openAt(fd, marker, unix.O_PATH, 0)
	if err != nil || !d.validWitness() {
		return b, errUnsafe
	}
	if fresh {
		if !d.initialize() {
			return b, errUnsafe
		}
		d.history, err = openAt(fd, budgetDir, unix.O_DIRECTORY, 0)
	}
	if err != nil || !d.attached() {
		return b, errUnsafe
	}
	if fresh {
		b.Last = currentHour()
		return b, d.persist(b)
	}
	raw, err := d.read()
	if err != nil {
		return b, errUnsafe
	}
	b, ok := decodeBudget(raw, currentHour())
	if !ok {
		return b, errUnsafe
	}
	d.previous = raw
	return b, nil
}

// A missing history alone never authorizes a fresh allowance. Consume the
// operator's single-use marker durably before creating any accounting state.
func (d *disk) initialize() bool {
	fd := int(d.dir.Fd())
	return unix.Renameat2(fd, budgetNew, fd, budgetWitness, unix.RENAME_NOREPLACE) == nil &&
		d.dir.Sync() == nil && unix.Mkdirat(fd, budgetDir, 0700) == nil && d.dir.Sync() == nil
}

func (d *disk) validWitness() bool {
	st, err := d.witness.Stat()
	return err == nil && st.Size() == 0 && private(d.witness, unix.S_IFREG|0600)
}

func (d *disk) anonymous() (*os.File, error) {
	return openAt(int(d.dir.Fd()), ".", unix.O_TMPFILE|unix.O_RDWR|unix.O_EXCL, 0600)
}

func (d *disk) read() ([]byte, error) {
	f, err := openAt(int(d.history.Fd()), budgetName, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if !private(f, unix.S_IFREG|0600) {
		return nil, errUnsafe
	}
	return io.ReadAll(io.LimitReader(f, 1024))
}

// Only ENOENT proves absence. A dangling symlink is still an entry.
func absent(fd int, name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == unix.ENOENT
}

func sameChild(fd int, name string, pinned *os.File) bool {
	current, err := openAt(fd, name, unix.O_PATH, 0)
	if err != nil {
		return false
	}
	defer func() { _ = current.Close() }()
	before, err := pinned.Stat()
	if err != nil {
		return false
	}
	now, err := current.Stat()
	return err == nil && os.SameFile(before, now)
}

// Check the same invariants on open and across each reservation. A detached
// directory could otherwise present stale accounting at restart.
func (d *disk) attached() bool {
	fd := int(d.dir.Fd())
	return private(d.dir, unix.S_IFDIR|0700) && private(d.history, unix.S_IFDIR|0700) &&
		d.validWitness() && sameChild(fd, budgetWitness, d.witness) && sameChild(fd, budgetDir, d.history) &&
		absent(fd, budgetNew) && absent(int(d.history.Fd()), budgetTmp)
}

// Persist the reservation before spending it. Ambiguous writes, e.g. a
// leftover temporary file, stop admission rather than resetting history.
func (d *disk) persist(b budget) error {
	if !d.attached() {
		return errUnsafe
	}
	fd := int(d.history.Fd())
	flags := uint(unix.RENAME_NOREPLACE)
	if d.previous != nil {
		flags = 0
		raw, err := d.read()
		if err != nil || !bytes.Equal(raw, d.previous) {
			return errUnsafe
		}
	}
	f, err := openAt(fd, budgetTmp, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY, 0600)
	if err != nil {
		return errUnsafe
	}
	data := b.encode()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if f.Close() != nil || err != nil || unix.Renameat2(fd, budgetTmp, fd, budgetName, flags) != nil ||
		d.history.Sync() != nil || !d.attached() {
		return errUnsafe
	}
	d.previous = data
	return nil
}

func (d *disk) close() error {
	var err error
	if d.history != nil {
		err = d.history.Close()
	}
	if d.witness != nil {
		err = errors.Join(err, d.witness.Close())
	}
	if d.dir != nil {
		err = errors.Join(err, d.dir.Close())
	}
	return err
}

func freeBytes(fd int) int64 {
	var fs unix.Statfs_t
	if unix.Fstatfs(fd, &fs) != nil || fs.Frsize < 512 || fs.Frsize > 1<<20 || fs.Bavail > fs.Bfree || fs.Bfree > fs.Blocks ||
		fs.Bavail > math.MaxInt64/uint64(fs.Frsize) {
		return -1
	}
	return int64(fs.Bavail) * int64(fs.Frsize)
}
