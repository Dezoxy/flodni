package retention

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// Simulate a verified cold restore at the same paths with all root
// directories replaced. Keep the original inodes allocated during the test.
func replaceRoot(t *testing.T, root string) {
	t.Helper()
	old := root + ".old"
	must(t, os.Rename(root, old))
	must(t, os.Mkdir(root, 0700))
	entries, err := os.ReadDir(old)
	must(t, err)
	for _, entry := range entries {
		must(t, os.Rename(filepath.Join(old, entry.Name()), filepath.Join(root, entry.Name())))
	}
}

func TestRetireRebindColdRestore(t *testing.T) {
	f := setup(t, 8)
	original, err := os.ReadFile(f.path(6))
	must(t, err)
	f.throughDay13(t)
	r := f.run(t, 24*time.Hour)
	if r.Moved.Count != 2 {
		t.Fatal(r)
	}
	before := f.ledger(t)
	for _, root := range []string{f.Catalog, f.Library, f.Staging, f.Bridge} {
		replaceRoot(t, root)
	}
	for _, mode := range []string{"preview", "apply", "restore"} {
		f.Mode = mode
		if mode == "restore" {
			f.RestoreID = f.ids[6]
		}
		f.fail(t)
	}
	must(t, os.Symlink(f.target(6), f.link(6)))
	f.Mode = "rebind"
	f.RestoreID = ""
	f.BackupVerified = false
	f.fail(t)
	f.BackupVerified = true
	f.RestoreID = f.ids[6]
	f.fail(t)
	f.RestoreID = ""
	r = f.run(t, time.Hour)
	if !r.Valid() || r.Active.Count != 6 || r.Referenced.Count != 6 || r.Eligible.Count != 0 || r.Moved.Count != 0 || r.Restored.Count != 0 || r.Quarantined.Count != 2 || r.GrowthBytesPerDay != nil || r.DaysToQuota != nil {
		t.Fatal(r)
	}
	if saved := ReadReport(f.Catalog); saved == nil || *saved != r {
		t.Fatal("missing recovery report")
	}
	after := f.ledger(t)
	if after.Catalog == before.Catalog || after.Baseline < before.Baseline || after.Last < before.Last || after.Reserved != before.Reserved || after.Day != before.Day || len(after.Absent) != 0 || len(after.Samples) != 0 {
		t.Fatal("lost safeguards or retained history")
	}
	for i, id := range before.Roots {
		if after.Roots[i] == id {
			t.Fatal("stale root binding")
		}
	}
	f.Mode = "apply"
	f.fail(t) // A verified held reference is still offline.
	f.Mode = "restore"
	f.RestoreID = f.ids[6]
	if r := f.run(t, time.Hour); r.Restored.Count != 1 || r.Referenced.Count != 7 {
		t.Fatal(r)
	}
	got, err := os.ReadFile(f.path(6))
	must(t, err)
	if !bytes.Equal(got, original) {
		t.Fatal("restored manifest changed")
	}
}

func TestRetireRebindRestartsGrace(t *testing.T) {
	f := setup(t, 4)
	f.throughDay13(t)
	prior := f.ledger(t)
	replaceRoot(t, f.Staging)
	f.Mode = "rebind"
	r := f.run(t, -time.Hour)
	if r.Unlinked.Count != 1 || r.Eligible.Count != 0 || r.Moved.Count != 0 {
		t.Fatal(r)
	}
	l := f.ledger(t)
	if l.Last != prior.Last || len(l.Absent) != 0 || len(l.Samples) != 0 {
		t.Fatal("clock rollback or residual age")
	}
	f.Mode = "apply"
	f.now = f.now.Add(2 * time.Hour)
	f.throughDay13(t)
	if r := f.run(t, 24*time.Hour); r.Moved.Count != 1 {
		t.Fatal(r)
	}
}

func TestRetireRebindRequiresInitializedLedger(t *testing.T) {
	f := setup(t, 4)
	f.Mode = "rebind"
	f.fail(t)
	if _, err := os.Stat(filepath.Join(f.Catalog, stateDir)); !os.IsNotExist(err) {
		t.Fatal("rebind initialized state")
	}
	f.Mode = "apply"
	f.run(t, 0)
	f.Mode = "rebind"
	before := f.ledger(t)
	old := ReadReport(f.Catalog)
	f.fail(t)
	if !reflect.DeepEqual(before, f.ledger(t)) || !reflect.DeepEqual(old, ReadReport(f.Catalog)) {
		t.Fatal("identical roots changed state")
	}
	replaceRoot(t, f.Bridge)
	file := filepath.Join(f.Catalog, stateDir, stateFile)
	write(t, file, "{}")
	f.fail(t)
	must(t, os.Remove(file))
	f.fail(t)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("recreated missing ledger")
	}
}

func TestRetireRebindNeverCommitsFailedInventory(t *testing.T) {
	for _, test := range []string{"busy", "changed prefix", "cancel", "link", "journal", "active", "held", "report", "ledger", "root"} {
		t.Run(test, func(t *testing.T) {
			f := setup(t, 4)
			f.throughDay13(t)
			f.run(t, 24*time.Hour)
			old := f.ledger(t)
			replaceRoot(t, f.Catalog)
			f.Mode = "rebind"
			journal := filepath.Join(f.Bridge, "usenet.json")
			if test == "busy" {
				write(t, journal, `{"job":{}}`)
			}
			if test == "changed prefix" {
				f.TargetPrefix = "/different/usenet"
				for i := range 3 {
					must(t, os.Remove(f.link(i)))
					must(t, os.Symlink(f.target(i), f.link(i)))
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			change := func() {
				switch test {
				case "cancel":
					cancel()
				case "link":
					must(t, os.Symlink(f.target(0), f.link(9)))
				case "journal":
					write(t, journal, "{} ")
				case "active":
					write(t, f.path(0), "invalid")
				case "held":
					write(t, f.held(3), "invalid")
				case "report":
					path := filepath.Join(f.Catalog, stateDir, reportFile)
					must(t, os.Remove(path))
					must(t, os.Mkdir(path, 0700))
				case "ledger":
					state, err := openDirectory(nil, filepath.Join(f.Catalog, stateDir))
					must(t, err)
					defer func() { _ = state.Close() }()
					changed := old
					changed.Baseline++
					must(t, writeJSON(state, stateFile, changed.record()))
				case "root":
					replaceRoot(t, f.Staging)
				}
			}
			r, err := run(ctx, f.Options, f.now.Add(time.Hour), change)
			if test == "busy" {
				if err != nil || r.Status != "deferred" {
					t.Fatal("busy pass not deferred")
				}
			} else if err == nil || r.Status != "failed" {
				t.Fatalf("invalid pass: %+v %v", r, err)
			}
			if got := f.ledger(t); got.Catalog != old.Catalog || got.Roots != old.Roots || got.Reserved != old.Reserved {
				t.Fatal("failed pass changed roots or budget")
			}
		})
	}
}

func TestRetireRebindKeepsLossGuard(t *testing.T) {
	f := setup(t, 8)
	f.run(t, 0)
	replaceRoot(t, f.Library)
	for i := range 2 {
		must(t, os.Rename(f.link(i), filepath.Join(f.Staging, filepath.Base(f.link(i)))))
	}
	f.Mode = "rebind"
	f.run(t, time.Hour)
	if f.ledger(t).Baseline != 6 {
		t.Fatal("rebind weakened the loss guard")
	}
	f.Mode = "apply"
	f.fail(t)
}

func TestRetireRebindOnlyAfterRechecks(t *testing.T) {
	f := setup(t, 4)
	f.run(t, 0)
	replaceRoot(t, f.Bridge)
	journal := filepath.Join(f.Bridge, "usenet.json")
	write(t, journal, `{"job":{}}`)
	for _, mode := range []string{"preview", "apply"} {
		f.Mode = mode
		f.fail(t)
	}
	write(t, journal, "{}")
	f.Mode = "rebind"
	if r, err := run(t.Context(), f.Options, f.now.Add(time.Hour), func() { write(t, journal, "{} ") }); err == nil || r.Status != "failed" {
		t.Fatal("accepted changed journal")
	}
	if r := ReadReport(f.Catalog); r == nil || r.Mode != "rebind" || r.Status != "failed" {
		t.Fatal("stale success after failed recheck")
	}
}

func TestRetireRebindOnlyHeldLibraryLinks(t *testing.T) {
	f := setup(t, 8)
	f.throughDay13(t)
	f.run(t, 24*time.Hour)
	old := f.ledger(t)
	replaceRoot(t, f.Library)
	for i := range 6 {
		must(t, os.Remove(f.link(i)))
	}
	f.Mode = "rebind"
	// Neither a staging link nor an arbitrary library alias can establish
	// a valid Usenet library. The held video name must match exactly.
	staged := filepath.Join(f.Staging, ".pending")
	must(t, os.Symlink(f.target(6), staged))
	f.fail(t)
	must(t, os.Symlink(f.target(6)+"x", f.link(6)))
	f.fail(t)
	must(t, os.Remove(f.link(6)))
	must(t, os.Remove(staged))
	for _, i := range []int{6, 7} {
		must(t, os.Symlink(f.target(i), f.link(i)))
	}
	r := f.run(t, time.Hour)
	if !r.Valid() || r.Referenced != (Total{}) || r.Unlinked != r.Active || r.Quarantined.Count != 2 || f.ledger(t).Baseline != old.Baseline {
		t.Fatal(r)
	}
	if saved := ReadReport(f.Catalog); saved == nil || *saved != r {
		t.Fatal("missing recovery report")
	}
	bad := r
	bad.Quarantined = Total{}
	if bad.Valid() {
		t.Fatal("accepted empty rebind")
	}
	bad = r
	bad.Mode = "apply"
	if bad.Valid() {
		t.Fatal("accepted apply without active references")
	}
	f.Mode = "apply"
	f.fail(t)
	f.Mode = "restore"
	for i := 6; i < 8; i++ {
		f.RestoreID = f.ids[i]
		got := f.run(t, time.Hour)
		if got.Referenced.Count != int64(i-5) || got.Quarantined.Count != int64(7-i) || got.Restored.Count != 1 {
			t.Fatal(got)
		}
	}
	f.Mode = "apply"
	f.RestoreID = ""
	f.fail(t) // The original mass-loss baseline still applies.
}

func TestRetireRebindEarlyFailureReplacesSuccess(t *testing.T) {
	for _, name := range []string{"key", "catalog", "quarantine", "journal", "changed again", "missing root"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 4)
			f.throughDay13(t)
			f.run(t, 24*time.Hour)
			old := f.ledger(t)
			f.Mode = "rebind"
			replaceRoot(t, f.Bridge)
			switch name {
			case "key":
				f.LoadKey = func() ([]byte, error) { return nil, errUnsafe }
			case "catalog":
				write(t, f.path(1), "invalid")
			case "quarantine":
				write(t, f.held(3), "damaged")
			case "journal":
				write(t, filepath.Join(f.Bridge, "usenet.json"), "invalid")
			case "changed again":
				f.LoadKey = func() ([]byte, error) { replaceRoot(t, f.Staging); return nil, nil }
			case "missing root":
				must(t, os.Rename(f.Staging, f.Staging+".old"))
			}
			f.fail(t)
			if report := ReadReport(f.Catalog); report == nil || report.Mode != "rebind" || report.Status != "failed" {
				t.Fatal("old success still published")
			}
			if !reflect.DeepEqual(old, f.ledger(t)) {
				t.Fatal("early failure changed ledger")
			}
		})
	}
}
