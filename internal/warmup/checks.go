package warmup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
	"os"
	"syscall"
)

const (
	checksSuffix   = ".checks"
	checkBlockSize = 1 << 20
	// MaxCheckWindowBytes caps each configured window. Tail alignment
	// can add up to one page minus one byte, requiring a 4097th slot.
	MaxCheckWindowBytes = 4 << 30
	checkMagic          = "FLDCHK01"
	checkHeaderSize     = len(checkMagic) + 40 + 6*8
)

var errInvalidChecks = errors.New("warmup: missing or invalid block checks")

// V1 uses only the expected window length for allocation. The header has
// a version, a canonical v1 hash and six big-endian uint64 fields, followed
// by one SHA-256 digest per block. A zero slot has no proof.
func checksSize(length int64) int64 {
	if length <= 0 || length > MaxCheckWindowBytes+tailPage-1 {
		return 0
	}
	return int64(checkHeaderSize) + (1+(length-1)/checkBlockSize)*sha256.Size
}

func checksFootprint(length int64) int64 {
	return fillBlockEnd(checksSize(length))
}

type checkWindow struct {
	path   string
	length int64
	header []byte
}

func (d *DiskWarmupCache) checkWindow(key FileKey, size int64, tail bool) (checkWindow, error) {
	if d == nil || !d.verifyBlocks || d.dir == "" || d.indexDir != d.dir ||
		size <= 0 || key.FileIdx <= 0 || len(key.Hash) != 40 {
		return checkWindow{}, os.ErrInvalid
	}
	id, err := hex.DecodeString(key.Hash)
	if err != nil || hex.EncodeToString(id) != key.Hash {
		return checkWindow{}, os.ErrInvalid
	}
	path := d.filePath(key.Hash, key.FileIdx)
	var start, kind int64
	length := min(FileSize, size)
	if tail {
		if TailWarmupSize <= 0 || TailWarmupSize > MaxCheckWindowBytes {
			return checkWindow{}, os.ErrInvalid
		}
		kind = 1
		path = d.tailPath(key.Hash, key.FileIdx)
		start, length = d.tailWindow(path, size)
	}
	if checksSize(length) == 0 || !tail && FileSize > MaxCheckWindowBytes {
		return checkWindow{}, os.ErrInvalid
	}
	header := make([]byte, 0, checkHeaderSize)
	header = append(header, checkMagic...)
	header = append(header, key.Hash...)
	for _, v := range [...]int64{int64(key.FileIdx), size, kind, start, length, checkBlockSize} {
		header = binary.BigEndian.AppendUint64(header, uint64(v))
	}
	return checkWindow{path, length, header}, nil
}

func (w checkWindow) digest(off int64) hash.Hash {
	h := sha256.New()
	_, _ = h.Write(w.header)
	var block [16]byte
	binary.BigEndian.PutUint64(block[:], uint64(off))
	binary.BigEndian.PutUint64(block[8:], uint64(min(checkBlockSize, w.length-off)))
	_, _ = h.Write(block[:])
	return h
}

func checkSlot(raw []byte, off int64) []byte {
	i := int64(checkHeaderSize) + off/checkBlockSize*sha256.Size
	return raw[i : i+sha256.Size]
}

func singleCheckFile(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1 && fi.Mode().IsRegular()
}

// Reject links, special files and I/O errors even when replacing a proof.
// A regular but malformed proof can be rebuilt from new verified writes.
func (w checkWindow) load(d *DiskWarmupCache) ([]byte, error) {
	f, err := d.openCacheFile(w.path+checksSuffix, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !singleCheckFile(fi) {
		return nil, os.ErrInvalid
	}
	if fi.Size() != checksSize(w.length) {
		return nil, errInvalidChecks
	}
	raw := make([]byte, fi.Size())
	if _, err = f.ReadAt(raw, 0); err != nil {
		return nil, err
	}
	if !bytes.Equal(raw[:checkHeaderSize], w.header) {
		return nil, errInvalidChecks
	}
	return raw, nil
}

func (w checkWindow) editableChecks(d *DiskWarmupCache) ([]byte, error) {
	raw, err := w.load(d)
	if !os.IsNotExist(err) && !errors.Is(err, errInvalidChecks) {
		return raw, err
	}
	raw = make([]byte, checksSize(w.length))
	copy(raw, w.header)
	return raw, nil
}

// readCheckedBlock reads exactly one full block into private caller scratch.
// The caller must discard dst on error and serve only slices of it on success.
func (d *DiskWarmupCache) readCheckedBlock(key FileKey, fileSize int64, tail bool, relativeOffset int64, dst []byte) error {
	w, err := d.checkWindow(key, fileSize, tail)
	if err != nil || relativeOffset < 0 || relativeOffset >= w.length || relativeOffset%checkBlockSize != 0 ||
		int64(len(dst)) != min(checkBlockSize, w.length-relativeOffset) {
		return os.ErrInvalid
	}
	before := d.removals.Load()
	raw, err := w.load(d)
	if err != nil {
		return err
	}
	slot := checkSlot(raw, relativeOffset)
	if [sha256.Size]byte(slot) == [sha256.Size]byte{} {
		return errInvalidChecks
	}
	return w.readBlock(d, relativeOffset, dst, slot, before, nil)
}

func (w checkWindow) readBlock(d *DiskWarmupCache, relativeOffset int64, dst, slot []byte, before int64, expected os.FileInfo) error {
	f, err := d.openCacheFile(w.path, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !singleCheckFile(fi) || fi.Size() > w.length || expected != nil && !sameCheckedVersion(fi, expected) {
		return errInvalidChecks
	}
	if _, err = f.ReadAt(dst, relativeOffset); err != nil {
		return err
	}
	h := w.digest(relativeOffset)
	_, _ = h.Write(dst)
	// Mounted reads revalidate their pinned windows across unrelated evictions.
	if !bytes.Equal(slot, h.Sum(nil)) || expected == nil && before != d.removals.Load() {
		return errInvalidChecks
	}
	return nil
}

// One contiguous prefix per active window under tailMu. Keep only the
// streaming digest and file identity, never media bytes or open handles.
type checkFragments map[string]*checkFragment

type checkFragment struct {
	header     []byte
	file       os.FileInfo
	generation int64
	next       int64
	h          hash.Hash
}

// sealWindow runs under tailMu after the final media write. Only verified
// source bytes enter new digests, including on a repair of an old window.
func (d *DiskWarmupCache) sealWindow(key FileKey, fileSize int64, tail bool, media *os.File, relativeOffset int64, verified []byte) error {
	return d.sealWindowWithPermit(context.Background(), key, fileSize, tail, media, relativeOffset, verified, false)
}

// held means the caller's physical lease includes this companion stage.
func (d *DiskWarmupCache) sealWindowWithPermit(ctx context.Context, key FileKey, fileSize int64, tail bool, media *os.File, relativeOffset int64, verified []byte, held bool) error {
	w, err := d.checkWindow(key, fileSize, tail)
	if err != nil {
		return err
	}
	frag := d.fragments[w.path]
	delete(d.fragments, w.path)
	if media == nil || relativeOffset < 0 || relativeOffset >= w.length || len(verified) == 0 ||
		int64(len(verified)) > w.length-relativeOffset {
		return os.ErrInvalid
	}
	fi, err := media.Stat()
	if err != nil || !singleCheckFile(fi) || fi.Size() > w.length || fi.Size() < relativeOffset+int64(len(verified)) {
		return os.ErrInvalid
	}
	current, err := d.statCacheFile(w.path)
	if err != nil || !os.SameFile(fi, current) {
		return os.ErrInvalid
	}
	generation := d.removals.Load()
	if frag != nil && (frag.generation != generation || !os.SameFile(frag.file, fi) ||
		!bytes.Equal(frag.header, w.header) || frag.next != relativeOffset) {
		frag = nil
	}
	var raw []byte
	for off := relativeOffset; len(verified) > 0; {
		base := off / checkBlockSize * checkBlockSize
		end := min(base+checkBlockSize, w.length)
		n := min(int64(len(verified)), end-off)
		if off == base {
			frag = &checkFragment{w.header, fi, generation, off, w.digest(base)}
		}
		data := verified[:n]
		verified = verified[n:]
		off += n
		if frag == nil {
			continue // no proof of the prefix
		}
		_, _ = frag.h.Write(data)
		frag.next = off
		if off == end {
			if raw == nil {
				raw, err = w.editableChecks(d)
				if err != nil {
					return err
				}
			}
			copy(checkSlot(raw, base), frag.h.Sum(nil))
			frag = nil
		}
	}
	if raw != nil {
		if err = media.Sync(); err != nil {
			return err
		}
		fi, err = media.Stat()
		if err != nil {
			return err
		}
		d.credit(w.path, allocatedBytes(fi))
		if err = ctx.Err(); err != nil {
			return err
		}
		if err = d.replaceChecks(ctx, w, raw, held); err != nil {
			return err
		}
	}
	if frag != nil {
		if d.fragments == nil {
			d.fragments = make(checkFragments)
		}
		if len(d.fragments) >= 16 {
			for path := range d.fragments {
				delete(d.fragments, path)
				break
			}
		}
		d.fragments[w.path] = frag
	}
	return nil
}

// A failed cleanup still occupies quota. Called under tailMu for private
// proof and coverage stages only.
func (d *DiskWarmupCache) removeCheckedStage(path string, estimate int64) bool {
	if err := d.removeCacheFile(path); err == nil || os.IsNotExist(err) {
		return true
	}
	if fi, err := d.statCacheFile(path); err == nil {
		estimate = allocatedBytes(fi)
	}
	d.credit(path, estimate)
	return false
}

// The old proof remains charged through staging. No other window is
// evicted to make room. A failed unlink keeps the stage in the ledger.
func (d *DiskWarmupCache) replaceChecks(ctx context.Context, w checkWindow, raw []byte, held bool) error {
	need := checksFootprint(w.length)
	room := d.QuotaBytes() - d.TrackedBytes()
	if room < need {
		return ErrNoRoom
	}
	finish, ok := d.allocation.reserveMedia(need, held)
	if !ok {
		return ErrNoRoom
	}
	settled := true
	defer func() { finish(settled) }()
	stage, path, err := d.createStage()
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if stage != nil {
			_ = stage.Close()
		}
		if !published {
			d.removeCheckedStage(path, need)
		}
	}()
	settled = false
	if _, err = stage.Write(raw); err != nil {
		return err
	}
	if err = stage.Sync(); err != nil {
		return err
	}
	fi, err := stage.Stat()
	if err != nil {
		return err
	}
	actual := allocatedBytes(fi)
	if actual > room {
		return ErrNoRoom
	}
	err = stage.Close()
	stage = nil
	if err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	final := w.path + checksSuffix
	if err = d.renameCacheFile(path, final); err != nil {
		return err
	}
	published = true
	d.credit(final, actual)
	if !d.syncFillDirectory() {
		return errInvalidChecks
	}
	settled = true
	return nil
}
