package torr

import (
	"context"
	"crypto/sha1"
	"errors"
	"math"
	"sort"
	"strings"

	"flodni/internal/gostorm/settings"
	"flodni/internal/gostorm/torr/state"
	"flodni/internal/gostorm/utils"

	"github.com/anacrolix/torrent/metainfo"
)

// ErrStoredPieceUnavailable means local verification could not supply a read.
// Callers can try the usual verified engine path.
var ErrStoredPieceUnavailable = errors.New("stored v1 piece unavailable")

const (
	storedMaxRecordBytes = 32 << 20
	storedMaxInfoBytes   = 16 << 20
	storedMaxFiles       = 16_384
	storedMaxPathBytes   = 4 << 10
	storedMaxPathsBytes  = 2 << 20
	storedMaxPieceBytes  = 16 << 20

	// These limits apply across one reader's lifetime, including failed
	// attempts. A scan that needs more falls back to the existing engine path.
	storedVerifyMaxPieces = 16
	storedVerifyMaxBytes  = 64 << 20
	storedVerifyMaxSpans  = 128
)

// StoredV1File maps one persisted file ID to authenticated v1 piece hashes.
// It is local to one preparation and must have only one caller at a time.
// The reader keeps at most one independently verified piece in memory.
type StoredV1File struct {
	hash       metainfo.Hash
	files      []fileExtent // metainfo order, which determines the piece layout
	target     fileExtent
	targetPath string
	totalBytes int64
	pieceLen   int64
	hashes     []byte

	piece        []byte
	cachedIndex  int64
	attempts     int
	attemptBytes int64
	attemptSpans int
	missed       [storedVerifyMaxPieces]int64
	missedCount  int
}

// LoadStoredV1File reads one authoritative settings record. It does not
// instantiate, wake or touch a live torrent. The caller should keep database
// and cache I/O behind a bounded worker when on a request deadline.
func LoadStoredV1File(ctx context.Context, hashHex string, fileID int, size int64) (*StoredV1File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	hash, ok := parseHash(hashHex)
	if !ok || fileID <= 0 || size <= 0 {
		return nil, ErrStoredPieceUnavailable
	}
	record := settings.GetTorrentBounded(hash, storedMaxRecordBytes)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if record == nil || record.TorrentSpec == nil || record.InfoHash != hash ||
		len(record.InfoBytes) == 0 || len(record.InfoBytes) > storedMaxInfoBytes {
		return nil, ErrStoredPieceUnavailable
	}
	files, err := decodeStoredPieceIDs(ctx, record.Data)
	if err != nil {
		return nil, err
	}
	return newStoredV1File(ctx, hash, fileID, size, record.InfoBytes, files)
}

// newStoredV1File binds the warmup IDs to the exact layout used by the
// engine. The file list saved locally is checked against the engine's sort so
// a stale record cannot silently select another file of identical size.
func newStoredV1File(ctx context.Context, hash metainfo.Hash, fileID int, size int64, rawInfo []byte, stored []*state.TorrentFileStat) (*StoredV1File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if fileID <= 0 || size <= 0 || len(stored) == 0 || len(stored) > storedMaxFiles ||
		len(rawInfo) == 0 || len(rawInfo) > storedMaxInfoBytes || sha1.Sum(rawInfo) != hash {
		return nil, ErrStoredPieceUnavailable
	}
	info, err := decodeStoredV1Info(ctx, rawInfo)
	if err != nil {
		return nil, err
	}
	if info.PieceLength <= 0 || info.PieceLength > storedMaxPieceBytes ||
		len(info.Pieces) == 0 || len(info.Pieces)%sha1.Size != 0 ||
		(len(info.Files) != 0 && info.Length != 0) || !storedPathPart(info.BestName()) {
		return nil, ErrStoredPieceUnavailable
	}
	files := info.UpvertedFiles()
	if len(files) != len(stored) || fileID > len(stored) {
		return nil, ErrStoredPieceUnavailable
	}
	layout := &StoredV1File{
		hash: hash, files: make([]fileExtent, len(files)), pieceLen: info.PieceLength,
		hashes: info.Pieces, cachedIndex: -1,
	}
	paths := make([]string, len(files))
	order := make([]int, len(files))
	pathsBytes := 0
	for i, file := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if file.Length < 0 || file.Length > math.MaxInt64-layout.totalBytes {
			return nil, ErrStoredPieceUnavailable
		}
		path := file.BestPath()
		if info.IsDir() && len(path) == 0 {
			return nil, ErrStoredPieceUnavailable
		}
		pathBytes := len(info.BestName())
		for _, part := range path {
			if !storedPathPart(part) || len(part)+1 > storedMaxPathBytes-pathBytes {
				return nil, ErrStoredPieceUnavailable
			}
			pathBytes += len(part) + 1
		}
		if pathBytes > storedMaxPathsBytes-pathsBytes {
			return nil, ErrStoredPieceUnavailable
		}
		pathsBytes += pathBytes
		paths[i] = strings.Join(append([]string{info.BestName()}, path...), "/")
		layout.files[i] = fileExtent{offset: layout.totalBytes, length: file.Length}
		layout.totalBytes += file.Length
		order[i] = i
	}
	if layout.totalBytes <= 0 || 1+(layout.totalBytes-1)/layout.pieceLen != int64(info.NumPieces()) {
		return nil, ErrStoredPieceUnavailable
	}
	less := func(left, right int) bool {
		return utils.CompareStrings(paths[order[left]], paths[order[right]])
	}
	sort.Slice(order, less)
	for i, index := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		recorded := stored[i]
		// If natural sort cannot distinguish two paths, skip the local
		// optimization rather than relying on how sort breaks a tie.
		if (i > 0 && !less(i-1, i)) || recorded == nil || recorded.Id != i+1 ||
			recorded.Path != paths[index] || recorded.Length != layout.files[index].length {
			return nil, ErrStoredPieceUnavailable
		}
		layout.files[index].id = recorded.Id
		if recorded.Id == fileID {
			layout.target = layout.files[index]
			layout.targetPath = paths[index]
		}
	}
	if layout.target.length != size {
		return nil, ErrStoredPieceUnavailable
	}
	return layout, nil
}

func storedPathPart(part string) bool {
	return part != "" && part != "." && part != ".." &&
		len(part) <= storedMaxPathBytes && !strings.ContainsAny(part, "/\\\x00")
}

// PieceRange returns the inclusive torrent piece indexes and full piece bytes
// needed to verify the target file's range. It performs no I/O. It describes
// the range even when the corresponding bytes are already local.
func (f *StoredV1File) PieceRange(off, n int64) (first, last, bytes int64, ok bool) {
	if f == nil || off < 0 || n <= 0 || off > f.target.length || n > f.target.length-off {
		return 0, 0, 0, false
	}
	start := f.target.offset + off
	first, last = start/f.pieceLen, (start+n-1)/f.pieceLen
	bytes = (last-first)*f.pieceLen + f.PieceBytes(last)
	return first, last, bytes, true
}

// PieceBytes returns the torrent piece's actual length, or zero for an
// invalid index. The final piece may be shorter than the advertised length.
func (f *StoredV1File) PieceBytes(index int64) int64 {
	if f == nil || index < 0 || index >= int64(len(f.hashes)/sha1.Size) {
		return 0
	}
	return min(f.pieceLen, f.totalBytes-index*f.pieceLen)
}

// ReadAtVerified fills dst using independently verified bytes. read must
// read only passive local storage and return the complete requested range.
// Checksum comparison always uses the same buffer that supplies the bytes
// to the caller, even if an SSD entry is evicted or changes during the read.
func (f *StoredV1File) ReadAtVerified(ctx context.Context, dst []byte, off int64, read func(ctx context.Context, fileID int, size, off int64, dst []byte) (int, error)) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if len(dst) == 0 {
		return 0, nil
	}
	first, last, _, ok := f.PieceRange(off, int64(len(dst)))
	if !ok || read == nil {
		return 0, ErrStoredPieceUnavailable
	}
	filled := 0
	start := f.target.offset + off
	for index := first; index <= last; index++ {
		if err := f.verifyPiece(ctx, index, read); err != nil {
			return filled, err
		}
		rel := max(int64(0), start-index*f.pieceLen)
		filled += copy(dst[filled:], f.piece[rel:])
	}
	return filled, nil
}

func (f *StoredV1File) verifyPiece(ctx context.Context, index int64, read func(context.Context, int, int64, int64, []byte) (int, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.cachedIndex == index {
		return nil
	}
	for _, missed := range f.missed[:f.missedCount] {
		if missed == index {
			return ErrStoredPieceUnavailable
		}
	}
	size := f.PieceBytes(index)
	if size <= 0 || f.attempts >= storedVerifyMaxPieces || size > storedVerifyMaxBytes-f.attemptBytes {
		return ErrStoredPieceUnavailable
	}
	f.attempts++
	f.attemptBytes += size
	// Keep the previous verified piece intact until we actually start
	// refilling its backing buffer.
	f.cachedIndex = -1
	if int64(cap(f.piece)) < size {
		f.piece = make([]byte, size)
	} else {
		f.piece = f.piece[:size]
	}
	err := f.fillPiece(ctx, index, read)
	if err == nil {
		f.cachedIndex = index
	} else if errors.Is(err, ErrStoredPieceUnavailable) {
		f.missed[f.missedCount] = index
		f.missedCount++
	}
	return err
}

func (f *StoredV1File) fillPiece(ctx context.Context, index int64, read func(context.Context, int, int64, int64, []byte) (int, error)) error {
	pos := index * f.pieceLen
	end := pos + int64(len(f.piece))
	first := sort.Search(len(f.files), func(i int) bool {
		return f.files[i].offset+f.files[i].length > pos
	})
	covered := 0
	for _, file := range f.files[first:] {
		if file.offset >= end {
			break
		}
		if file.length == 0 {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.attemptSpans >= storedVerifyMaxSpans || file.offset > pos {
			return ErrStoredPieceUnavailable
		}
		to := min(end, file.offset+file.length)
		chunk := f.piece[covered : covered+int(to-pos)]
		f.attemptSpans++
		n, readErr := read(ctx, file.id, file.length, pos-file.offset, chunk)
		if err := ctx.Err(); err != nil {
			return err
		}
		if readErr != nil || n != len(chunk) {
			return ErrStoredPieceUnavailable
		}
		covered += n
		pos = to
	}
	if covered != len(f.piece) {
		return ErrStoredPieceUnavailable
	}
	have := sha1.Sum(f.piece)
	if err := ctx.Err(); err != nil {
		return err
	}
	want := [sha1.Size]byte(f.hashes[index*sha1.Size:][:sha1.Size])
	if have != want {
		return ErrStoredPieceUnavailable
	}
	return nil
}
