package daemon

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"math"
	"slices"
	"testing"

	bolt "go.etcd.io/bbolt"
)

const parallelStoreTestMarker = "subtitle-pass-v1-parallel"

func TestSubtitlePassParallelStoreReadsMarkedCheckpoint(t *testing.T) {
	store := openSubtitlePassTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	head := subtitlePassTestHead('a', 3)
	head.Phase, head.State, head.Limit = subtitlePassPeers, subtitlePassRunning, 100
	head.Charged, head.Spent, head.InFlight = 20, 20, true
	rows := subtitlePassTestRows(3)
	rows[0].Tries, rows[2].Tries = 1, 1
	writeParallelStoreTestCheckpoint(t, store, head, rows, `,"pending":5`, parallelStoreTestMarker)
	got, gotRows, err := store.load(t.Context())
	if err != nil || got.ID != head.ID || !got.InFlight || !slices.Equal(gotRows, rows) {
		t.Fatalf("marked checkpoint failed to load, head=%+v rows=%d err=%v", got, len(gotRows), err)
	}
}

// Use a v1 head as the base, then add the new fields without the new encoder.
// This also lets the tests exercise valid checksums over invalid data.
func writeParallelStoreTestCheckpoint(t *testing.T, store *subtitlePassStore, v1 subtitlePassHead, rows []subtitlePassRow, fields, marker string) {
	t.Helper()
	if err := store.replace(t.Context(), v1, rows); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket(passBucket)
		old := bucket.Get(passHeadKey)
		data := bytes.Clone(old[:len(old)-sha256.Size-1])
		data = append(data, fields...)
		data = append(data, '}')
		sum := sha256.Sum256(data)
		if err := bucket.Put(passHeadKey, append(data, sum[:]...)); err != nil {
			return err
		}
		if marker != "" {
			_, err := tx.CreateBucket([]byte(marker))
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSubtitlePassParallelStoreRejectsMalformedCheckpoints(t *testing.T) {
	for _, test := range []struct {
		name, fields, marker string
		modify               func(*subtitlePassHead)
		changeDB             func(*bolt.Tx) error
	}{
		{name: "missing marker", fields: `,"pending":1`},
		{name: "spurious marker", marker: parallelStoreTestMarker},
		{name: "unknown marker", fields: `,"pending":1`, marker: "subtitle-pass-v99"},
		{name: "extra root", fields: `,"pending":1`, marker: parallelStoreTestMarker, changeDB: func(tx *bolt.Tx) error {
			_, err := tx.CreateBucket([]byte("unexpected-root"))
			return err
		}},
		{name: "nonempty marker", fields: `,"pending":1`, marker: parallelStoreTestMarker, changeDB: func(tx *bolt.Tx) error {
			return tx.Bucket([]byte(parallelStoreTestMarker)).Put([]byte("extra"), []byte{1})
		}},
		{name: "unexpected marker sequence", fields: `,"pending":1`, marker: parallelStoreTestMarker, changeDB: func(tx *bolt.Tx) error {
			return tx.Bucket([]byte(parallelStoreTestMarker)).SetSequence(1)
		}},
		{name: "invalid checksum", fields: `,"pending":1`, marker: parallelStoreTestMarker, changeDB: func(tx *bolt.Tx) error {
			bucket := tx.Bucket(passBucket)
			raw := bytes.Replace(bucket.Get(passHeadKey), []byte(`"pending":1`), []byte(`"pending":2`), 1)
			return bucket.Put(passHeadKey, raw)
		}},
		{name: "unattempted row", fields: `,"pending":2`, marker: parallelStoreTestMarker},
		{name: "outside remaining sweep", fields: `,"pending":8`, marker: parallelStoreTestMarker},
		{name: "outside mask width", fields: `,"pending":18446744073709551616`, marker: parallelStoreTestMarker},
		{name: "not enough rows after cursor", fields: `,"pending":4`, marker: parallelStoreTestMarker, modify: func(h *subtitlePassHead) { h.Cursor = 1 }},
		{name: "cursor cannot be ahead", fields: `,"ahead":1`, marker: parallelStoreTestMarker, modify: func(h *subtitlePassHead) { h.InFlight = false }},
		{name: "overlap", fields: `,"pending":2,"ahead":2`, marker: parallelStoreTestMarker},
		{name: "too many attempts", fields: `,"pending":7`, marker: parallelStoreTestMarker},
		{name: "in flight without pending", fields: `,"ahead":2`, marker: parallelStoreTestMarker},
		{name: "pending without in flight", fields: `,"pending":1`, marker: parallelStoreTestMarker, modify: func(h *subtitlePassHead) { h.InFlight = false }},
		{name: "pending outside peer phase", fields: `,"pending":1`, marker: parallelStoreTestMarker, modify: func(h *subtitlePassHead) { h.Phase = subtitlePassLocal }},
		{name: "pending on paused head", fields: `,"pending":1`, marker: parallelStoreTestMarker, modify: func(h *subtitlePassHead) { h.State = subtitlePassPaused }},
		{name: "pending without charge", fields: `,"pending":1`, marker: parallelStoreTestMarker, modify: func(h *subtitlePassHead) { h.Charged, h.Spent = 0, 0 }},
		{name: "ahead on completed head", fields: `,"ahead":2`, marker: parallelStoreTestMarker, modify: func(h *subtitlePassHead) { h.InFlight, h.State = false, subtitlePassComplete }},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openSubtitlePassTestStore(t, t.TempDir())
			t.Cleanup(func() { _ = store.Close() })
			head := subtitlePassTestHead('a', 3)
			head.Phase, head.State, head.Limit = subtitlePassPeers, subtitlePassRunning, 100
			head.Charged, head.Spent, head.InFlight = 20, 20, true
			if test.modify != nil {
				test.modify(&head)
			}
			rows := subtitlePassTestRows(3)
			rows[0].Tries, rows[2].Tries = 1, 1
			writeParallelStoreTestCheckpoint(t, store, head, rows, test.fields, test.marker)
			if test.changeDB != nil {
				if err := store.db.Update(test.changeDB); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := store.load(t.Context()); !errors.Is(err, errSubtitlePassStore) {
				t.Fatalf("malformed checkpoint load error = %v", err)
			}
			if err := store.save(head.ID, head, -1, subtitlePassRow{}); !errors.Is(err, errSubtitlePassStore) {
				t.Fatalf("malformed checkpoint save error = %v", err)
			}
			if err := store.replace(t.Context(), subtitlePassTestHead('b', 3), rows); !errors.Is(err, errSubtitlePassStore) {
				t.Fatalf("malformed checkpoint replace error = %v", err)
			}
		})
	}
}

func TestSubtitlePassParallelStorePreservesV1Records(t *testing.T) {
	store := openSubtitlePassTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	head := subtitlePassTestHead('a', 1)
	head.Phase, head.State, head.Limit = subtitlePassPeers, subtitlePassRunning, 100
	head.Charged, head.Observed, head.Spent, head.InFlight = 20, 7, 20, true
	rows := subtitlePassTestRows(1)
	rows[0].Tries = 1
	// This is the exact v1 encoding, including an unmarked grant.
	const v1JSON = `{"id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","phase":"bounded-fetch","state":"running","census":{"movies":1,"tv":0,"invalid":0,"duplicates":0},"cursor":0,"per_kind":0,"limit":100,"charged":20,"observed":7,"unknown":0,"spent":20,"in_flight":true,"local_done":false,"budget_closed":false}`
	raw := append(subtitlePassRowKey(1), v1JSON...)
	checksum := sha256.Sum256(raw)
	wantHead := append(raw, checksum[:]...)
	wantRow := append(bytes.Clone(rows[0].Digest[:]), 0, 1, 0)
	wantRow = append(wantRow, "pending"...)
	if err := store.replace(t.Context(), head, rows); err != nil {
		t.Fatal(err)
	}
	if err := store.db.View(func(tx *bolt.Tx) error {
		root := tx.Cursor()
		key, val := root.First()
		extra, _ := root.Next()
		if !bytes.Equal(key, passBucket) || val != nil || extra != nil {
			t.Fatal("v1 checkpoint has a different root shape")
		}
		bucket := tx.Bucket(passBucket)
		if !bytes.Equal(bucket.Get(passHeadKey), wantHead) || !bytes.Equal(bucket.Bucket(passRowsKey).Get(subtitlePassRowKey(0)), wantRow) {
			t.Fatal("v1 checkpoint bytes changed")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)

	// A paused legacy head is also readable even if it carries an in-flight grant.
	head.State = subtitlePassPaused
	if err := store.save(head.ID, head, -1, subtitlePassRow{}); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)
	head.settleInterrupted()
	if head.Unknown != 1 || head.Pending != 0 || head.InFlight {
		t.Fatalf("legacy interruption was not counted once: %+v", head)
	}
}

func TestSubtitlePassParallelStoreSettlesDifferentRowsAndReturnsToV1(t *testing.T) {
	store := openSubtitlePassTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	head := subtitlePassTestHead('a', 5)
	head.Phase, head.State, head.Limit = subtitlePassPeers, subtitlePassRunning, 100
	rows := subtitlePassTestRows(5)
	if err := store.replace(t.Context(), head, rows); err != nil {
		t.Fatal(err)
	}
	head.Pending, head.InFlight, head.Charged, head.Spent = 1, true, 10, 10
	rows[0].Tries = 1
	if err := store.save(head.ID, head, 0, rows[0]); err != nil {
		t.Fatal(err)
	}
	next := head
	next.Pending, next.Charged, next.Spent = 5, 20, 20
	wrong := rows[1]
	wrong.Tries = 1
	if err := store.save(head.ID, next, 1, wrong); !errors.Is(err, errSubtitlePassStore) {
		t.Fatalf("grant for the wrong row returned %v", err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)

	head = next
	rows[2].Tries = 1
	if err := store.save(head.ID, head, 2, rows[2]); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreMarker(t, store, true)

	head.Pending, head.Ahead, head.Observed = 1, 4, 8
	rows[2].Outcome, rows[2].Ready = "peers", true
	if err := store.save(head.ID, head, 2, rows[2]); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)

	head.Cursor, head.Pending, head.Ahead, head.InFlight = 1, 0, 2, false
	rows[0].Outcome, rows[0].Ready = "peers", true
	if err := store.save(head.ID, head, 0, rows[0]); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreMarker(t, store, true)

	head.Cursor, head.Ahead, head.State = 3, 0, subtitlePassPaused
	rows[1].Outcome, rows[1].Ready = "cache", true
	if err := store.save(head.ID, head, 1, rows[1]); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)
	requireParallelStoreMarker(t, store, false)
}

func TestSubtitlePassParallelStoreLastWindowOffset(t *testing.T) {
	store := openSubtitlePassTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	rows := subtitlePassTestRows(subtitlePassWindow + 1)
	head := subtitlePassTestHead('a', len(rows))
	head.Phase, head.State, head.Limit = subtitlePassPeers, subtitlePassRunning, 100
	head.Cursor, head.Pending, head.InFlight = 1, uint64(1)<<(subtitlePassWindow-1), true
	head.Charged, head.Spent, rows[len(rows)-1].Tries = 10, 10, 1
	if err := store.replace(t.Context(), head, rows); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)

	invalid := head
	invalid.Cursor++
	if err := store.save(head.ID, invalid, -1, subtitlePassRow{}); !errors.Is(err, errSubtitlePassStore) {
		t.Fatalf("out-of-sweep bit validation error = %v", err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)
}

func TestSubtitlePassParallelStoreReverseRecoveryCountsEveryUnsettledAttempt(t *testing.T) {
	dir := t.TempDir()
	store := openSubtitlePassTestStore(t, dir)
	head := subtitlePassTestHead('a', 5)
	head.Phase, head.State, head.Limit = subtitlePassPeers, subtitlePassRunning, 100
	head.Cursor, head.Sweep = 1, 1
	head.Pending, head.Ahead, head.InFlight = 5, 2, true
	head.Charged, head.Spent, head.Observed, head.Unknown = 20, 21, 12, 4
	rows := subtitlePassTestRows(5)
	rows[1].Tries, rows[3].Tries = 1, 2
	rows[2].Outcome, rows[2].Ready = "peers", true
	if err := store.replace(t.Context(), head, rows); err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openSubtitlePassTestStore(t, dir)
	t.Cleanup(func() { _ = store.Close() })
	got, gotRows, err := store.load(t.Context())
	if err != nil || got != head || !slices.Equal(gotRows, rows) {
		t.Fatalf("reverse checkpoint recovery, head=%+v rows=%d err=%v", got, len(gotRows), err)
	}
	got.settleInterrupted()
	got.settleInterrupted()
	head.State, head.Unknown, head.Pending, head.InFlight = subtitlePassPaused, 6, 0, false
	got.State = subtitlePassPaused
	if got != head {
		t.Fatalf("wrong accounting after recovering two attempts: %+v", got)
	}
	if err := store.save(head.ID, head, -1, subtitlePassRow{}); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreCheckpoint(t, store, head, rows)
	requireParallelStoreMarker(t, store, true)

	latest := subtitlePassTestHead('b', 5)
	if err := store.replace(t.Context(), latest, rows); err != nil {
		t.Fatal(err)
	}
	requireParallelStoreCheckpoint(t, store, latest, rows)
	requireParallelStoreMarker(t, store, false)

	got.Pending, got.InFlight, got.Unknown = 5, true, math.MaxInt64-1
	got.settleInterrupted()
	if got.Unknown != math.MaxInt64 || got.Pending != 0 || got.InFlight || got.Ahead != 2 {
		t.Fatalf("wrong recovery at counter saturation: %+v", got)
	}
}

func TestSubtitlePassParallelStoreStopKeepsLedgerAndClearsMarker(t *testing.T) {
	for _, test := range []struct {
		name       string
		pauseFirst bool
	}{
		{name: "stop paused", pauseFirst: true},
		{name: "stop running"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := openSubtitlePassTestStore(t, t.TempDir())
			t.Cleanup(func() { _ = store.Close() })
			head := subtitlePassTestHead('a', 4)
			head.Phase, head.State, head.Limit = subtitlePassPeers, subtitlePassRunning, 100
			head.Cursor, head.Pending, head.Ahead, head.InFlight = 1, 1, 2, true
			head.Charged, head.Observed, head.Spent, head.Unknown = 20, 12, 21, 4
			rows := subtitlePassTestRows(4)
			rows[1].Tries, rows[2].Tries = 1, 1
			rows[2].Outcome, rows[2].Ready = "peers", true
			if err := store.replace(t.Context(), head, rows); err != nil {
				t.Fatal(err)
			}
			p := &subtitlePass{store: store}
			job := &subtitlePassJob{ctx: t.Context(), halt: subtitlePassStopRequested}
			if test.pauseFirst {
				pause := &subtitlePassJob{ctx: t.Context(), halt: subtitlePassPauseRequested}
				p.finish(pause, head, nil)
				head.State, head.Reason = subtitlePassPaused, "operator_pause"
				head.Unknown, head.Pending, head.InFlight = 5, 0, false
				requireParallelStoreCheckpoint(t, store, head, rows)
				requireParallelStoreMarker(t, store, true)
				job = &subtitlePassJob{ctx: t.Context(), request: subtitlePassRequest{Action: "stop", ID: head.ID}}
			}

			p.finish(job, head, nil)
			head.State, head.Reason = subtitlePassStopped, "operator_stop"
			head.Unknown, head.Pending, head.Ahead, head.InFlight = 5, 0, 0, false
			requireParallelStoreCheckpoint(t, store, head, rows)
			requireParallelStoreMarker(t, store, false)
		})
	}
}

func requireParallelStoreCheckpoint(t *testing.T, store *subtitlePassStore, want subtitlePassHead, wantRows []subtitlePassRow) {
	t.Helper()
	got, gotRows, err := store.load(t.Context())
	if err != nil || got != want || !slices.Equal(gotRows, wantRows) {
		t.Fatalf("unexpected checkpoint, head=%+v rows=%+v err=%v", got, gotRows, err)
	}
}

func requireParallelStoreMarker(t *testing.T, store *subtitlePassStore, want bool) {
	t.Helper()
	if err := store.db.View(func(tx *bolt.Tx) error {
		root := tx.Cursor()
		key, val := root.First()
		extra, _ := root.Next()
		if !bytes.Equal(key, passBucket) || val != nil {
			t.Fatal("v1 checkpoint bucket missing")
		}
		if want && !bytes.Equal(extra, []byte(parallelStoreTestMarker)) || !want && extra != nil {
			t.Fatalf("unexpected marker, extra=%q want marker=%v", extra, want)
		}
		if want {
			bucket := tx.Bucket(extra)
			if bucket == nil {
				t.Fatal("marker is not a bucket")
			}
			if markerKey, _ := bucket.Cursor().First(); markerKey != nil {
				t.Fatal("marker bucket is not empty")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
