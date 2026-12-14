package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func subtitlePassTestHead(id byte, n int) subtitlePassHead {
	return subtitlePassHead{
		ID: strings.Repeat(string(id), 32), Phase: "dry-run", State: "completed",
		Census: subtitlePassCensus{Movies: n},
	}
}

func subtitlePassTestRows(n int) []subtitlePassRow {
	rows := make([]subtitlePassRow, n)
	for i := range rows {
		binary.BigEndian.PutUint64(rows[i].Digest[:], uint64(i+1))
		rows[i].Kind, rows[i].Outcome = "movies", "pending"
	}
	return rows
}

func openSubtitlePassTestStore(t *testing.T, dir string) *subtitlePassStore {
	t.Helper()
	store, err := openSubtitlePassStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestSubtitlePassStoreRoundTripAndRefusesStaleSave(t *testing.T) {
	dir := t.TempDir()
	store := openSubtitlePassTestStore(t, dir)
	h, rows, err := store.load(t.Context())
	if err != nil || h.ID != "" || rows != nil {
		t.Fatalf("new store unexpectedly has rows, head = %+v, err=%v", h, err)
	}
	head := subtitlePassTestHead('a', 2)
	want := subtitlePassTestRows(2)
	if err := store.replace(t.Context(), head, want); err != nil {
		t.Fatal(err)
	}
	head.Phase, head.Limit = subtitlePassPeers, 20
	head.Charged, head.Spent, head.InFlight = 16, 16, true
	want[0].Tries = 1
	if err := store.save(head.ID, head, 0, want[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.save(strings.Repeat("b", 32), head, 0, want[0]); err == nil {
		t.Fatal("stale run ID accepted")
	}
	if err := store.save(head.ID, head, 0, want[1]); err == nil {
		t.Fatal("different identity accepted")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	store = openSubtitlePassTestStore(t, dir)
	t.Cleanup(func() { _ = store.Close() })
	h, rows, err = store.load(t.Context())
	if err != nil || h != head || len(rows) != len(want) || rows[0] != want[0] || rows[1] != want[1] {
		t.Fatalf("checkpoint did not survive reopen: head=%+v rows=%d err=%v", h, len(rows), err)
	}
	if err := store.save(head.ID, head, 0, subtitlePassRow{
		Digest: want[0].Digest, Kind: "movies", Outcome: "/private/media.mkv",
	}); err == nil {
		t.Fatal("path somehow accepted as an outcome")
	}
	raw, err := os.ReadFile(filepath.Join(dir, subtitlePassStoreName))
	if err != nil || bytes.Contains(raw, []byte("/private/media.mkv")) {
		t.Fatalf("unexpected contents: %v", err)
	}
}

func TestSubtitlePassStoreReplaceRollback(t *testing.T) {
	store := openSubtitlePassTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	head := subtitlePassTestHead('a', 2)
	rows := subtitlePassTestRows(2)
	if err := store.replace(t.Context(), head, rows); err != nil {
		t.Fatal(err)
	}
	bad := rows[1]
	rows[1] = rows[0]
	if err := store.replace(t.Context(), subtitlePassTestHead('b', 2), rows); err == nil {
		t.Fatal("replace accepted duplicate digest after deleting prior bucket")
	}
	rows[1] = bad
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := store.replace(ctx, subtitlePassTestHead('b', 2), rows); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled replace = %v", err)
	}
	actual, got, err := store.load(t.Context())
	if err != nil || actual != head || len(got) != 2 || got[1] != bad {
		t.Fatalf("previous checkpoint lost on rollback: actual=%+v rows=%d err=%v", actual, len(got), err)
	}
}

func TestSubtitlePassStoreLargestSnapshotReplacement(t *testing.T) {
	dir := t.TempDir()
	store := openSubtitlePassTestStore(t, dir)
	t.Cleanup(func() { _ = store.Close() })
	rows := subtitlePassTestRows(subtitlePassItemLimit)
	// Exercise the longest accepted outcome for both generations.
	for i := range rows {
		rows[i].Outcome = strings.Repeat("x", subtitlePassTokenLimit)
	}
	for generation, id := range []byte{'a', 'b', 'c'} {
		head := subtitlePassTestHead(id, len(rows))
		for i := range rows {
			rows[i].Digest[31] = byte(generation)
		}
		if err := store.replace(t.Context(), head, rows); err != nil {
			t.Fatalf("generation %d: %v", generation, err)
		}
		actual, got, err := store.load(t.Context())
		if err != nil || actual != head || len(got) != len(rows) || got[len(got)-1] != rows[len(rows)-1] {
			t.Fatalf("generation %d: wrong head or row count, err=%v", generation, err)
		}
		stat, err := os.Stat(filepath.Join(dir, subtitlePassStoreName))
		if err != nil || stat.Size() > subtitlePassStoreLimit {
			t.Fatalf("generation %d: file size or stat issue: %v", generation, err)
		}
		t.Logf("generation %d: checkpoint uses %d bytes", generation, stat.Size())
	}
}

func TestSubtitlePassStoreRefusesOversizeAndUnsafeFiles(t *testing.T) {
	for _, name := range []string{"oversize", "loose permissions", "symlink", "hard link"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, subtitlePassStoreName)
			mode := os.FileMode(0600)
			if name == "loose permissions" {
				mode = 0644
			}
			target := path
			if name == "symlink" {
				target = filepath.Join(dir, "target")
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(target, nil, mode); err != nil {
				t.Fatal(err)
			}
			if name == "oversize" {
				if err := os.Truncate(path, subtitlePassStoreLimit+1); err != nil {
					t.Fatal(err)
				}
			}
			if name == "hard link" {
				if err := os.Link(path, filepath.Join(dir, "alias")); err != nil {
					t.Fatal(err)
				}
			}
			if s, err := openSubtitlePassStore(dir); err == nil {
				_ = s.Close()
				t.Fatal("unsafe store opened")
			}
		})
	}
}

func TestSubtitlePassStoreRejectsCorruptCountAndVersion(t *testing.T) {
	for _, name := range []string{"large count", "valid JSON number mutation", "different version"} {
		t.Run(name, func(t *testing.T) {
			store := openSubtitlePassTestStore(t, t.TempDir())
			t.Cleanup(func() { _ = store.Close() })
			head := subtitlePassTestHead('a', 1)
			if err := store.replace(t.Context(), head, subtitlePassTestRows(1)); err != nil {
				t.Fatal(err)
			}
			if err := store.db.Update(func(tx *bolt.Tx) error {
				b := tx.Bucket(passBucket)
				raw := bytes.Clone(b.Get(passHeadKey))
				switch name {
				case "large count":
					binary.BigEndian.PutUint32(raw[:4], subtitlePassItemLimit+1)
					checksum := sha256.Sum256(raw[:len(raw)-sha256.Size])
					copy(raw[len(raw)-sha256.Size:], checksum[:])
					return b.Put(passHeadKey, raw)
				case "valid JSON number mutation":
					changed := bytes.Replace(raw, []byte(`"limit":0`), []byte(`"limit":9`), 1)
					if bytes.Equal(raw, changed) {
						return errors.New("fixture could not mutate JSON number")
					}
					return b.Put(passHeadKey, changed)
				default:
					_, err := tx.CreateBucket([]byte("subtitle-pass-v2"))
					return err
				}
			}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := store.load(t.Context()); err == nil {
				t.Fatal("corrupt store loaded")
			}
		})
	}
}

func TestSubtitlePassStorePhysicalQuota(t *testing.T) {
	dir := t.TempDir()
	store := openSubtitlePassTestStore(t, dir)
	t.Cleanup(func() { _ = store.Close() })
	head := subtitlePassTestHead('a', 1)
	if err := store.replace(t.Context(), head, subtitlePassTestRows(1)); err != nil {
		t.Fatal(err)
	}
	err := store.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(passBucket).Put([]byte("oversized"), make([]byte, subtitlePassStoreLimit))
	})
	if err == nil {
		t.Fatal("Bolt allowed the physical data file to grow past its cap")
	}
	stat, err := os.Stat(filepath.Join(dir, subtitlePassStoreName))
	if err != nil {
		t.Fatal(err)
	}
	if stat.Size() > subtitlePassStoreLimit {
		t.Fatalf("failed transaction exceeded cap: %d bytes", stat.Size())
	}
	if loaded, _, err := store.load(t.Context()); err != nil || loaded != head {
		t.Fatalf("prior checkpoint lost after refused growth: %v", err)
	}
}

func TestSubtitlePassStoreRefusesBudgetAndAttemptRegression(t *testing.T) {
	store := openSubtitlePassTestStore(t, t.TempDir())
	t.Cleanup(func() { _ = store.Close() })
	head := subtitlePassTestHead('a', 1)
	head.Phase, head.Limit = subtitlePassPeers, 100
	head.Charged, head.Observed, head.Spent, head.Unknown = 64, 75, 96, 1
	rows := subtitlePassTestRows(1)
	rows[0].Tries = 1
	if err := store.replace(t.Context(), head, rows); err != nil {
		t.Fatal(err)
	}
	for name, modify := range map[string]func(*subtitlePassHead){
		"charged regression":   func(h *subtitlePassHead) { h.Charged-- },
		"spent regression":     func(h *subtitlePassHead) { h.Spent-- },
		"observed regression":  func(h *subtitlePassHead) { h.Observed-- },
		"unknown regression":   func(h *subtitlePassHead) { h.Unknown-- },
		"charged over limit":   func(h *subtitlePassHead) { h.Charged, h.Spent = 101, 101 },
		"replace limit":        func(h *subtitlePassHead) { h.Limit++ },
		"spent below charged":  func(h *subtitlePassHead) { h.Charged = 97 },
		"spent below observed": func(h *subtitlePassHead) { h.Observed = 97 },
		"unknown phase":        func(h *subtitlePassHead) { h.Phase = "idle" },
		"unknown state":        func(h *subtitlePassHead) { h.State = "idle" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := head
			modify(&changed)
			if err := store.save(head.ID, changed, -1, subtitlePassRow{}); err == nil {
				t.Fatal("invalid budget or state was saved")
			}
		})
	}
	for _, tries := range []int{0, 3} {
		changed := rows[0]
		changed.Tries = tries
		if err := store.save(head.ID, head, 0, changed); err == nil {
			t.Fatalf("invalid attempts (%d) were saved", tries)
		}
	}
	got, loaded, err := store.load(t.Context())
	if err != nil || got != head || len(loaded) != 1 || loaded[0] != rows[0] {
		t.Fatalf("refused transaction changed checkpoint: %v", err)
	}
}
