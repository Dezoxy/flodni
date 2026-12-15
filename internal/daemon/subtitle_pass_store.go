package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/bits"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/sys/unix"
)

const (
	subtitlePassStoreName  = "subtitle-pass.db"
	subtitlePassStoreLimit = 64 << 20
	subtitlePassHeadLimit  = 2048
	subtitlePassRowPrefix  = 35 // digest, kind, tries, ready
	subtitlePassTokenLimit = 32

	subtitlePassWindow      = 64
	subtitlePassWorkerLimit = 2
)

var (
	errSubtitlePassStore = errors.New("subtitle pass checkpoint unavailable")
	passBucket           = []byte("subtitle-pass-v1")
	passParallelBucket   = []byte("subtitle-pass-v1-parallel")
	passHeadKey          = []byte("head")
	passRowsKey          = []byte("rows")
)

type subtitlePassRow struct {
	Digest        [32]byte
	Kind, Outcome string
	Tries         int
	Ready         bool
}

type subtitlePassHead struct {
	ID           string             `json:"id"`
	Phase        string             `json:"phase"`
	State        string             `json:"state"`
	Reason       string             `json:"reason,omitempty"`
	Census       subtitlePassCensus `json:"census"`
	Cursor       int                `json:"cursor"`
	Sweep        int                `json:"sweep,omitempty"`
	PerKind      int                `json:"per_kind"`
	Limit        int64              `json:"limit"`
	Charged      int64              `json:"charged"`
	Observed     int64              `json:"observed"`
	Unknown      int64              `json:"unknown"`
	Spent        int64              `json:"spent"`
	InFlight     bool               `json:"in_flight"`
	LocalDone    bool               `json:"local_done"`
	BudgetClosed bool               `json:"budget_closed"`

	// Bit offsets are relative to Cursor in logical sweep order.
	Pending uint64 `json:"pending,omitempty"`
	Ahead   uint64 `json:"ahead,omitempty"`
}

func (head subtitlePassHead) hasParallelState() bool {
	return head.Pending|head.Ahead != 0
}

func (head *subtitlePassHead) settleInterrupted() {
	unsettled := bits.OnesCount64(head.Pending)
	if !head.hasParallelState() && head.InFlight {
		unsettled = 1
	}
	head.Unknown = subtitlePassAdd(head.Unknown, int64(unsettled))
	head.Pending, head.InFlight = 0, false
}

type subtitlePassStore struct {
	db   *bolt.DB
	root *os.File
}

func openSubtitlePassStore(dir string) (*subtitlePassStore, error) {
	if dir == "" {
		return nil, errSubtitlePassStore
	}
	root, err := os.OpenFile(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errSubtitlePassStore
	}
	info, err := root.Stat()
	if err != nil || info.Mode().Perm()&0022 != 0 {
		_ = root.Close()
		return nil, errSubtitlePassStore
	}
	db, err := bolt.Open(filepath.Join(dir, subtitlePassStoreName), 0600, &bolt.Options{
		Timeout: time.Second, MaxSize: subtitlePassStoreLimit,
		OpenFile: func(path string, flags int, mode os.FileMode) (*os.File, error) {
			if path != filepath.Join(dir, subtitlePassStoreName) {
				return nil, errSubtitlePassStore
			}
			return openSubtitlePassFile(root, path, flags, mode)
		},
	})
	if err != nil {
		_ = root.Close()
		return nil, errSubtitlePassStore
	}
	// Keep the sidecar's directory entry durable too. Bolt syncs its own pages.
	if err := root.Sync(); err != nil {
		_ = db.Close()
		_ = root.Close()
		return nil, errSubtitlePassStore
	}
	return &subtitlePassStore{db: db, root: root}, nil
}

func openSubtitlePassFile(root *os.File, path string, flags int, mode os.FileMode) (*os.File, error) {
	fd, err := unix.Openat(int(root.Fd()), subtitlePassStoreName, flags|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, uint32(mode.Perm()))
	if err != nil {
		return nil, errSubtitlePassStore
	}
	f := os.NewFile(uintptr(fd), path)
	info, err := f.Stat()
	if err == nil && privateSubtitlePlanFile(info) && info.Size() <= subtitlePassStoreLimit {
		return f, nil
	}
	_ = f.Close()
	return nil, errSubtitlePassStore
}

func (s *subtitlePassStore) Close() error { return errors.Join(s.db.Close(), s.root.Close()) }

func (s *subtitlePassStore) load(ctx context.Context) (head subtitlePassHead, rows []subtitlePassRow, err error) {
	err = s.db.View(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if emptyStore(tx) {
			return nil
		}
		var n int
		var b *bolt.Bucket
		head, n, b = readSubtitlePassCheckpoint(tx)
		if b == nil {
			return errSubtitlePassStore
		}
		rows = make([]subtitlePassRow, 0, n)
		unique := make(map[[32]byte]bool, n)
		if err := b.ForEach(func(k, v []byte) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if len(k) != 4 || len(rows) >= n || int(binary.BigEndian.Uint32(k)) != len(rows) {
				return errSubtitlePassStore
			}
			row, ok := decodeSubtitlePassRow(v)
			if !ok || unique[row.Digest] {
				return errSubtitlePassStore
			}
			unique[row.Digest] = true
			rows = append(rows, row)
			return nil
		}); err != nil {
			return err
		}
		if len(rows) != n {
			return errSubtitlePassStore
		}
		return nil
	})
	if err != nil {
		return subtitlePassHead{}, nil, subtitlePassStoreError(ctx, err)
	}
	return head, rows, nil
}

func (s *subtitlePassStore) replace(ctx context.Context, head subtitlePassHead, rows []subtitlePassRow) error {
	data, ok := encodeSubtitlePassHead(head, len(rows))
	if !ok {
		return errSubtitlePassStore
	}
	err := s.db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !emptyStore(tx) {
			if _, _, b := readSubtitlePassCheckpoint(tx); b == nil {
				return errSubtitlePassStore
			}
			if err := tx.DeleteBucket(passBucket); err != nil {
				return err
			}
		}
		b, err := tx.CreateBucket(passBucket)
		if err != nil {
			return err
		}
		r, err := b.CreateBucket(passRowsKey)
		if err != nil {
			return err
		}
		r.FillPercent = 0.85
		unique := make(map[[32]byte]bool, len(rows))
		for i, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			raw, ok := encodeSubtitlePassRow(row)
			if !ok || unique[row.Digest] {
				return errSubtitlePassStore
			}
			unique[row.Digest] = true
			if err := r.Put(subtitlePassRowKey(i), raw); err != nil {
				return err
			}
		}
		if err := writeSubtitlePassCheckpoint(tx, head, len(rows), data); err != nil {
			return err
		}
		return ctx.Err()
	})
	return subtitlePassStoreError(ctx, err)
}

func (s *subtitlePassStore) save(expectedID string, head subtitlePassHead, index int, row subtitlePassRow) error {
	err := s.db.Update(func(tx *bolt.Tx) error {
		old, n, rows := readSubtitlePassCheckpoint(tx)
		if rows == nil || old.ID != expectedID || head.ID != expectedID ||
			old.Census != head.Census || old.PerKind != head.PerKind || index < -1 || index >= n ||
			(old.Limit > 0 && head.Limit != old.Limit) ||
			head.Charged < old.Charged || head.Observed < old.Observed ||
			head.Spent < old.Spent || head.Unknown < old.Unknown {
			return errSubtitlePassStore
		}
		data, ok := encodeSubtitlePassHead(head, n)
		if !ok {
			return errSubtitlePassStore
		}
		if index >= 0 {
			k := subtitlePassRowKey(index)
			oldRow, ok := decodeSubtitlePassRow(rows.Get(k))
			if !ok || oldRow.Digest != row.Digest || oldRow.Kind != row.Kind || row.Tries < oldRow.Tries {
				return errSubtitlePassStore
			}
			raw, ok := encodeSubtitlePassRow(row)
			if !ok {
				return errSubtitlePassStore
			}
			if err := rows.Put(k, raw); err != nil {
				return err
			}
		}
		return writeSubtitlePassCheckpoint(tx, head, n, data)
	})
	return subtitlePassStoreError(context.Background(), err)
}

func subtitlePassStoreError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errSubtitlePassStore
}

func emptyStore(tx *bolt.Tx) bool {
	k, _ := tx.Cursor().First()
	return k == nil
}

func readSubtitlePassCheckpoint(tx *bolt.Tx) (subtitlePassHead, int, *bolt.Bucket) {
	var head subtitlePassHead
	root := tx.Cursor()
	key, val := root.First()
	if !bytes.Equal(key, passBucket) || val != nil {
		return head, 0, nil
	}
	extra, val := root.Next()
	marked := extra != nil
	if marked {
		more, _ := root.Next()
		if more != nil || !bytes.Equal(extra, passParallelBucket) || val != nil || !validSubtitlePassMarker(tx) {
			return head, 0, nil
		}
	}
	b := tx.Bucket(passBucket)
	if b == nil {
		return head, 0, nil
	}
	head, n, ok := decodeSubtitlePassHead(b.Get(passHeadKey))
	if !ok || head.hasParallelState() != marked {
		return head, 0, nil
	}
	rows := b.Bucket(passRowsKey)
	if rows == nil || !validSubtitlePassPendingRows(head, n, rows) {
		return head, 0, nil
	}
	return head, n, rows
}

func validSubtitlePassMarker(tx *bolt.Tx) bool {
	marker := tx.Bucket(passParallelBucket)
	if marker == nil || marker.Sequence() != 0 {
		return false
	}
	key, _ := marker.Cursor().First()
	return key == nil
}

func writeSubtitlePassCheckpoint(tx *bolt.Tx, head subtitlePassHead, n int, data []byte) error {
	b := tx.Bucket(passBucket)
	if !validSubtitlePassPendingRows(head, n, b.Bucket(passRowsKey)) {
		return errSubtitlePassStore
	}
	// The v1 reader rejects any extra root. Create or remove the marker in
	// the same transaction as the fields that require it.
	marked := tx.Bucket(passParallelBucket) != nil
	switch {
	case head.hasParallelState() && !marked:
		if _, err := tx.CreateBucket(passParallelBucket); err != nil {
			return err
		}
	case !head.hasParallelState() && marked:
		if err := tx.DeleteBucket(passParallelBucket); err != nil {
			return err
		}
	}
	return b.Put(passHeadKey, data)
}

func validSubtitlePassPendingRows(head subtitlePassHead, n int, rows *bolt.Bucket) bool {
	for pending := head.Pending; pending != 0; {
		offset := bits.TrailingZeros64(pending)
		index := subtitlePassVisitIndex(n, head.Cursor+offset, head.Sweep)
		row, ok := decodeSubtitlePassRow(rows.Get(subtitlePassRowKey(index)))
		if !ok || row.Tries == 0 {
			return false
		}
		pending &^= 1 << offset
	}
	return true
}

// Each header stores a big-endian row count, JSON counters and a SHA-256
// checksum over both. Bolt's meta pages have checksums of their own, but
// the committed leaf values do not.
func decodeSubtitlePassHead(raw []byte) (head subtitlePassHead, n int, ok bool) {
	const overhead = 4 + sha256.Size
	if len(raw) <= overhead || len(raw) > subtitlePassHeadLimit {
		return head, 0, false
	}
	end := len(raw) - sha256.Size
	checksum := sha256.Sum256(raw[:end])
	if !bytes.Equal(checksum[:], raw[end:]) {
		return head, 0, false
	}
	n = int(binary.BigEndian.Uint32(raw[:4]))
	ok = n <= subtitlePassItemLimit && json.Unmarshal(raw[4:end], &head) == nil &&
		validSubtitlePassHead(head, n)
	return head, n, ok
}

func encodeSubtitlePassHead(head subtitlePassHead, n int) ([]byte, bool) {
	if !validSubtitlePassHead(head, n) {
		return nil, false
	}
	data, err := json.Marshal(head)
	if err != nil || len(data)+4+sha256.Size > subtitlePassHeadLimit {
		return nil, false
	}
	raw := append(subtitlePassRowKey(n), data...)
	checksum := sha256.Sum256(raw)
	return append(raw, checksum[:]...), true
}

func validSubtitlePassHead(head subtitlePassHead, n int) bool {
	c := head.Census
	if n < 0 || n > subtitlePassItemLimit || head.Cursor < 0 || head.Cursor > n ||
		head.Sweep < 0 || head.Sweep > 1 || head.Sweep != 0 && head.Phase != subtitlePassPeers ||
		head.PerKind < 0 || head.PerKind > subtitlePassItemLimit || c.Movies < 0 || c.Movies > subtitlePassItemLimit ||
		c.TV < 0 || c.TV > subtitlePassItemLimit-c.Movies || c.Invalid < 0 || c.Invalid > c.Movies+c.TV ||
		c.Duplicates < 0 || c.Duplicates > c.Movies+c.TV-c.Invalid ||
		n > c.Movies+c.TV-c.Invalid-c.Duplicates ||
		head.Limit < 0 || head.Charged < 0 || head.Observed < 0 || head.Unknown < 0 ||
		head.Charged > head.Limit || head.Spent < head.Charged || head.Spent < head.Observed {
		return false
	}
	switch head.Phase {
	case subtitlePassDry, subtitlePassLocal, subtitlePassPeers, subtitlePassVerify:
	default:
		return false
	}
	switch head.State {
	case subtitlePassRunning, subtitlePassPaused, subtitlePassStopped, subtitlePassComplete, subtitlePassFailed:
	default:
		return false
	}
	if head.hasParallelState() && !validSubtitlePassParallelState(head, n) {
		return false
	}
	if len(head.ID) != 32 || (head.Reason != "" && !validSubtitlePassToken(head.Reason)) {
		return false
	}
	id, err := hex.DecodeString(head.ID)
	return err == nil && hex.EncodeToString(id) == head.ID
}

func validSubtitlePassParallelState(head subtitlePassHead, n int) bool {
	pending := bits.OnesCount64(head.Pending)
	return head.Phase == subtitlePassPeers && head.State != subtitlePassComplete &&
		bits.Len64(head.Pending|head.Ahead) <= min(subtitlePassWindow, n-head.Cursor) &&
		head.Ahead&1 == 0 && head.Pending&head.Ahead == 0 &&
		pending <= subtitlePassWorkerLimit && head.Charged >= int64(pending) &&
		head.InFlight == (pending != 0) && (pending == 0 || head.State == subtitlePassRunning)
}

func validSubtitlePassToken(s string) bool {
	if len(s) == 0 || len(s) > subtitlePassTokenLimit {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if !(b >= 'a' && b <= 'z' || b >= '0' && b <= '9' || b == '_' || b == '-') {
			return false
		}
	}
	return true
}

func subtitlePassRowKey(index int) []byte {
	return binary.BigEndian.AppendUint32(nil, uint32(index))
}

func encodeSubtitlePassRow(row subtitlePassRow) ([]byte, bool) {
	if row.Digest == ([32]byte{}) || row.Tries < 0 || row.Tries > 2 || !validSubtitlePassToken(row.Outcome) {
		return nil, false
	}
	var kind byte
	switch row.Kind {
	case "movies":
		kind = 0
	case "tv":
		kind = 1
	default:
		return nil, false
	}
	data := make([]byte, 0, subtitlePassRowPrefix+len(row.Outcome))
	data = append(data, row.Digest[:]...)
	ready := byte(0)
	if row.Ready {
		ready = 1
	}
	data = append(data, kind, byte(row.Tries), ready)
	return append(data, row.Outcome...), true
}

func decodeSubtitlePassRow(data []byte) (subtitlePassRow, bool) {
	if len(data) <= subtitlePassRowPrefix || len(data) > subtitlePassRowPrefix+subtitlePassTokenLimit ||
		data[32] > 1 || data[33] > 2 || data[34] > 1 {
		return subtitlePassRow{}, false
	}
	row := subtitlePassRow{
		Digest: [32]byte(data[:32]), Kind: [2]string{"movies", "tv"}[data[32]],
		Tries: int(data[33]), Ready: data[34] == 1, Outcome: string(data[subtitlePassRowPrefix:]),
	}
	return row, row.Digest != ([32]byte{}) && validSubtitlePassToken(row.Outcome)
}
