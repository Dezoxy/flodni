package warmup

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAuditMatchesAndMismatch(t *testing.T) {
	x := newCheckFixture(t, checkBlockSize+11, false)
	x.write(t, 0, bytes.Repeat([]byte{7}, checkBlockSize+11))
	if got := AuditCache(t.Context(), x.d.dir); got != (AuditReport{Complete: true, Windows: 1, Matched: 2}) || !got.Clean() {
		t.Fatalf("intact head: %+v", got)
	}
	if _, err := x.f.WriteAt([]byte{0}, checkBlockSize); err != nil {
		t.Fatal(err)
	}
	// An audit must not refresh access times or modify files and directory entries.
	snapshot := func() (out [3]syscall.Stat_t) {
		for i, path := range []string{x.d.dir, x.path, x.path + checksSuffix} {
			if err := syscall.Stat(path, &out[i]); err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	before := snapshot()
	got := AuditCache(t.Context(), x.d.dir)
	if got != (AuditReport{Complete: true, Windows: 1, Matched: 1, Mismatched: 1}) || got.Clean() {
		t.Fatalf("changed final block: %+v", got)
	}
	if snapshot() != before {
		t.Fatal("audit changed cache files or directory")
	}
}

func TestAuditPartialTailAndMissingBytes(t *testing.T) {
	x := newCheckFixture(t, 256<<20+53, true)
	x.write(t, 0, make([]byte, checkBlockSize))
	x.write(t, TailWarmupSize, make([]byte, 53))
	want := AuditReport{Complete: true, Windows: 1, Matched: 2, Unproven: 15}
	if got := AuditCache(t.Context(), x.d.dir); got != want || got.Clean() {
		t.Fatalf("partial tail: %+v", got)
	}
	if err := x.f.Truncate(TailWarmupSize); err != nil {
		t.Fatal(err)
	}
	want.Matched, want.Missing = 1, 1
	if got := AuditCache(t.Context(), x.d.dir); got != want {
		t.Fatalf("truncated tail: %+v", got)
	}
	if err := x.f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if err := x.f.Truncate(TailWarmupSize + 53); err != nil {
		t.Fatal(err)
	}
	want.Matched, want.Missing = 0, 2
	if got := AuditCache(t.Context(), x.d.dir); got != want {
		t.Fatalf("holes must not certify zeros: %+v", got)
	}
}

func TestAuditRejectsInvalidProof(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset int
		value  uint64
	}{
		{"wrong index", 0, 2}, {"wrong kind", 2, 1}, {"wrong start", 3, 1}, {"overflow length", 4, ^uint64(0)}, {"block size", 5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := newCheckFixture(t, 11, false)
			x.write(t, 0, make([]byte, 11))
			p := x.path + checksSuffix
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			binary.BigEndian.PutUint64(raw[len(checkMagic)+40+8*tc.offset:], tc.value)
			if err = os.WriteFile(p, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if got := AuditCache(t.Context(), x.d.dir); got != (AuditReport{Complete: true, Windows: 1, InvalidProof: 1}) {
				t.Fatalf("invalid proof: %+v", got)
			}
		})
	}
}

func TestAuditClassifiesMissingAndUnsafe(t *testing.T) {
	for _, which := range []string{"media", "proof"} {
		for _, kind := range []string{"absent", "symlink", "hardlink", "fifo"} {
			t.Run(which+" "+kind, func(t *testing.T) {
				x := newCheckFixture(t, 11, false)
				x.write(t, 0, make([]byte, 11))
				path := x.path
				if which == "proof" {
					path += checksSuffix
				}
				other := filepath.Join(t.TempDir(), "other")
				if err := os.Rename(path, other); err != nil {
					t.Fatal(err)
				}
				want := AuditReport{Windows: 1, Unsafe: 1}
				var err error
				switch kind {
				case "absent":
					want = AuditReport{Complete: true, Windows: 1, MissingProof: 1}
					if which == "media" {
						want.MissingProof, want.MissingMedia = 0, 1
					}
				case "symlink":
					err = os.Symlink(other, path)
				case "hardlink":
					err = os.Link(other, path)
				case "fifo":
					err = unix.Mkfifo(path, 0600)
				}
				if err != nil {
					t.Fatal(err)
				}
				if got := AuditCache(t.Context(), x.d.dir); got != want || got.Clean() {
					t.Fatalf("%+v, want %+v", got, want)
				}
			})
		}
	}
}

func TestAuditRootAndCancellation(t *testing.T) {
	x := newCheckFixture(t, 1, false)
	x.write(t, 0, []byte{1})
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Dir(x.d.dir), alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{"", ".", "/", filepath.Join(alias, filepath.Base(x.d.dir)), x.d.dir + "/../other"} {
		if got := AuditCache(t.Context(), root); got.Complete || got.Unsafe != 1 {
			t.Errorf("unsafe root: %+v", got)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := AuditCache(ctx, x.d.dir); got != (AuditReport{Canceled: true}) {
		t.Errorf("cancel: %+v", got)
	}
	if got := AuditCache(t.Context(), t.TempDir()); !got.Complete || got.Clean() {
		t.Fatalf("empty root: %+v", got)
	}
	if got := AuditCache(t.Context(), filepath.Join(t.TempDir(), "absent")); got.Complete || got.IOErrors != 1 {
		t.Fatalf("absent root: %+v", got)
	}
}

func TestAuditUnknownExtentsAndIO(t *testing.T) {
	x := newCheckFixture(t, 4, false)
	x.write(t, 0, []byte("data"))
	prev := seekFn
	t.Cleanup(func() { seekFn = prev })
	for _, err := range []error{unix.EINVAL, unix.EIO} {
		seekFn = func(int, int64, int) (int64, error) { return -1, err }
		want := AuditReport{Windows: 1, Unsupported: 1}
		if err == unix.EIO {
			want.Unsupported, want.IOErrors = 0, 1
		}
		if got := AuditCache(t.Context(), x.d.dir); got != want {
			t.Errorf("%+v, want %+v", got, want)
		}
	}
}

func TestAuditConcurrentChangesDiscardEvidence(t *testing.T) {
	for _, change := range []string{"media", "proof", "directory", "cancel"} {
		t.Run(change, func(t *testing.T) {
			x := newCheckFixture(t, 9, false)
			x.write(t, 0, []byte("synthetic"))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			prev := seekFn
			t.Cleanup(func() { seekFn = prev })
			seekFn = func(fd int, off int64, whence int) (int64, error) {
				// Both versions are pinned by the time the first extent is checked.
				seekFn = prev
				var err error
				switch change {
				case "media":
					_, err = x.f.WriteAt([]byte("!"), 9)
				case "proof":
					err = os.WriteFile(x.path+checksSuffix, []byte("changed"), 0600)
				case "directory":
					err = os.Rename(x.d.dir, filepath.Join(t.TempDir(), "moved"))
				case "cancel":
					cancel()
				}
				if err != nil {
					t.Fatal(err)
				}
				return prev(fd, off, whence)
			}
			got := AuditCache(ctx, x.d.dir)
			if got.Complete || got.Matched+got.Mismatched+got.Unproven+got.Missing != 0 ||
				change == "cancel" && !got.Canceled || change != "cancel" && got.Changed != 1 {
				t.Fatalf("unstable audit: %+v", got)
			}
		})
	}
}

func TestAuditProofBoundsAndIdentity(t *testing.T) {
	for _, test := range []string{"version", "foreign", "oversized", "trailing", "short", "zero slot", "oversized media"} {
		t.Run(test, func(t *testing.T) {
			x := newCheckFixture(t, 4, false)
			x.write(t, 0, []byte("data"))
			path := x.path + checksSuffix
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			want := AuditReport{Windows: 1, Complete: true, InvalidProof: 1}
			switch test {
			case "version":
				copy(raw, "FLDCHK02")
				want = AuditReport{Windows: 1, Unsupported: 1}
			case "foreign":
				raw[len(checkMagic)] = 'b'
			case "oversized":
				raw = make([]byte, checksSize(MaxCheckWindowBytes+tailPage-1)+1)
			case "trailing":
				raw = append(raw, 1)
			case "short":
				raw = raw[:len(raw)-1]
			case "zero slot":
				clear(checkSlot(raw, 0))
				want = AuditReport{Complete: true, Windows: 1, Unproven: 1}
			case "oversized media":
				if _, err := x.f.WriteAt([]byte{1}, 4); err != nil {
					t.Fatal(err)
				}
			}
			if err = os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if got := AuditCache(t.Context(), x.d.dir); got != want || got.Clean() {
				t.Fatalf("%+v, want %+v", got, want)
			}
		})
	}
}
