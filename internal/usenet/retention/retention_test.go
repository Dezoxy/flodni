package retention

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flodni/internal/usenet"

	"golang.org/x/sys/unix"
)

type fixture struct {
	Options
	now time.Time
	ids []string
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	must(t, os.WriteFile(path, []byte(body), 0600))
}

func setup(t *testing.T, n int) *fixture {
	t.Helper()
	dir := func() string { d := t.TempDir(); must(t, os.Chmod(d, 0700)); return d }
	f := &fixture{Options: Options{
		Catalog: dir(), Library: dir(), Staging: dir(), Bridge: dir(), TargetPrefix: "/virtual/usenet",
		QuotaBytes: usenet.DefaultCatalogQuotaBytes, GraceDays: 14, Mode: "apply", BackupVerified: true,
	}, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	write(t, filepath.Join(f.Bridge, "usenet.json"), "{}\n")
	for i := range n {
		f.add(t, i, i < n*3/4)
	}
	return f
}

func (f *fixture) add(t *testing.T, i int, link bool) {
	data := fmt.Sprintf(`[{"name":"video.mkv","size":9,"stride":9,"ids":["part%d@example.invalid"]}]`, i)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	f.ids = append(f.ids, id)
	write(t, f.path(i), data)
	if link {
		must(t, os.Symlink(f.target(i), f.link(i)))
	}
}
func (f *fixture) path(i int) string   { return filepath.Join(f.Catalog, f.ids[i]+".json") }
func (f *fixture) link(i int) string   { return filepath.Join(f.Library, fmt.Sprint(i)) }
func (f *fixture) target(i int) string { return filepath.Join(f.TargetPrefix, f.ids[i], "video.mkv") }
func (f *fixture) held(i int) string {
	return filepath.Join(f.Catalog, ".retirement", f.ids[i]+"."+f.ids[i], f.ids[i]+".json")
}
func (f *fixture) run(t *testing.T, delta time.Duration) Report {
	t.Helper()
	f.now = f.now.Add(delta)
	r, err := run(t.Context(), f.Options, f.now, nil)
	if err != nil || r.Status != "ok" {
		t.Fatalf("run: %+v %v", r, err)
	}
	return r
}
func (f *fixture) fail(t *testing.T) {
	t.Helper()
	if r, err := run(t.Context(), f.Options, f.now, nil); err == nil || r.Status != "failed" {
		t.Fatalf("unsafe success: %+v %v", r, err)
	}
}
func (f *fixture) throughDay13(t *testing.T) {
	t.Helper()
	f.run(t, 0)
	for day := 1; day < 14; day++ {
		if r := f.run(t, 24*time.Hour); r.Moved.Count != 0 || r.Eligible.Count != 0 {
			t.Fatalf("early on day %d: %+v", day, r)
		}
	}
}

func TestRetireInspectHoldUsesOnlyPinnedDirectory(t *testing.T) {
	f := setup(t, 4)
	dir := filepath.Dir(f.held(3))
	must(t, os.MkdirAll(dir, 0700))
	must(t, os.Rename(f.path(3), f.held(3)))
	state, err := openDirectory(nil, filepath.Dir(dir))
	must(t, err)
	defer func() { _ = state.Close() }()

	t.Chdir(t.TempDir())
	name := filepath.Base(dir)
	must(t, os.Mkdir(name, 0700))
	write(t, filepath.Join(name, filepath.Base(f.held(3))), "decoy")
	if id, _, err := inspectHold(state, name); err != nil || id != f.ids[3] {
		t.Fatalf("valid hold with working directory decoy: %q, %v", id, err)
	}
	must(t, os.Symlink("missing", filepath.Join(dir, ".extra")))
	if _, _, err := inspectHold(state, name); !errors.Is(err, errUnsafe) {
		t.Fatalf("hold with unexpected sibling: %v", err)
	}
}

func TestRetirePreviewApplyRestore(t *testing.T) {
	f := setup(t, 4)
	f.Mode = "preview"
	f.BackupVerified = false
	then := time.Unix(1, 0)
	must(t, os.Chtimes(f.path(3), then, then))
	r := f.run(t, 0)
	if r.Unlinked.Count != 1 || r.Eligible.Count != 0 || r.Referenced.Count != 3 || r.Active.Count != 4 || r.GrowthBytesPerDay != nil {
		t.Fatal(r)
	}
	f.Mode = "apply"
	f.fail(t)
	if _, err := os.Lstat(filepath.Join(f.Catalog, ".retirement")); !os.IsNotExist(err) {
		t.Fatal("preview or unverified apply wrote state")
	}
	f.BackupVerified = true
	f.throughDay13(t)
	if r := f.run(t, 24*time.Hour-time.Nanosecond); r.Moved.Count != 0 {
		t.Fatal(r)
	}
	f.Mode = "preview"
	if r := f.run(t, time.Nanosecond); r.Eligible.Count != 1 || r.Moved.Count != 0 {
		t.Fatal(r)
	}
	f.Mode = "apply"
	r = f.run(t, 0)
	if r.Active.Count != 3 || r.Unlinked.Count != 0 || r.Quarantined.Count != 1 || r.Moved != r.Quarantined || r.Moved.Bytes <= 0 {
		t.Fatal(r)
	}
	saved := ReadReport(f.Catalog)
	if saved == nil || saved.Moved != r.Moved || saved.AsOf != f.now {
		t.Fatal(saved)
	}
	body, err := json.Marshal(saved)
	must(t, err)
	if strings.Contains(string(body), f.ids[3]) || strings.Contains(string(body), "video") {
		t.Fatal("leaked private data")
	}
	if _, err := os.Lstat(f.path(3)); !os.IsNotExist(err) {
		t.Fatal("active still present")
	}
	for _, p := range []string{"state.json", "report.json"} {
		s, err := os.Stat(filepath.Join(f.Catalog, ".retirement", p))
		must(t, err)
		if s.Mode() != 0600 {
			t.Fatal(s.Mode())
		}
	}
	f.Mode = "restore"
	f.RestoreID = f.ids[3]
	f.BackupVerified = false
	f.fail(t)
	f.BackupVerified = true
	f.QuotaBytes = r.Active.Bytes + r.Moved.Bytes - 1
	f.fail(t)
	f.QuotaBytes++
	orig, err := os.ReadFile(f.held(3))
	must(t, err)
	write(t, f.path(3), string(orig))
	f.fail(t)
	must(t, os.Remove(f.path(3)))
	write(t, f.held(3), "damaged")
	f.fail(t)
	write(t, f.held(3), string(orig))
	r = f.run(t, 0)
	if r.Restored.Count != 1 || r.Quarantined.Count != 0 || r.Active.Count != 4 || r.Unlinked.Count != 1 {
		t.Fatal(r)
	}
	f.Mode = "apply"
	f.RestoreID = ""
	if r = f.run(t, time.Hour); r.Moved.Count != 0 {
		t.Fatal(r)
	}
}

func TestRetireResetGrace(t *testing.T) {
	for _, name := range []string{"linked", "staging", "jobs", "companion", "gap", "backwards", "replacement", "bad inventory", "interruption"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 4)
			f.throughDay13(t)
			f.now = f.now.Add(12 * time.Hour)
			switch name {
			case "linked", "staging":
				dir := f.Library
				if name == "staging" {
					dir = f.Staging
				}
				hidden := filepath.Join(dir, ".hidden")
				must(t, os.Mkdir(hidden, 0700))
				target, err := filepath.Rel(hidden, f.target(3))
				must(t, err)
				link := filepath.Join(hidden, ".link")
				must(t, os.Symlink(target, link))
				if r := f.run(t, 0); r.Referenced.Count != 4 {
					t.Fatal(r)
				}
				must(t, os.Remove(link))
			case "jobs", "companion":
				path := filepath.Join(f.Bridge, "usenet.json")
				body := `{"job":{"status":"Paused"}}`
				empty := "{}"
				if name == "companion" {
					path = filepath.Join(f.Bridge, "usenet-manifests.json")
					body = `{"version":1,"jobs":{"job":{}}}`
					empty = `{"version":1,"jobs":{}}`
				}
				write(t, path, body)
				if r, err := run(t.Context(), f.Options, f.now, nil); err != nil || r.Status != "deferred" || r.Moved.Count != 0 {
					t.Fatalf("%+v %v", r, err)
				}
				write(t, path, empty)
			case "gap":
				f.run(t, 24*time.Hour+time.Second)
			case "backwards":
				f.run(t, -13*time.Hour)
				f.now = f.now.Add(13 * time.Hour)
			case "replacement":
				b, err := os.ReadFile(f.path(3))
				must(t, err)
				write(t, f.path(3)+".new", string(b))
				must(t, os.Rename(f.path(3)+".new", f.path(3)))
			case "bad inventory":
				d := f.Staging
				f.Staging = filepath.Join(d, "missing")
				f.fail(t)
				f.Staging = d
			case "interruption":
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				f.now = f.now.Add(12 * time.Hour)
				if r, err := run(ctx, f.Options, f.now, cancel); err == nil || r.Status != "failed" {
					t.Fatal("interruption ignored")
				}
			}
			if r := f.run(t, 12*time.Hour); r.Moved.Count != 0 || r.Eligible.Count != 0 {
				t.Fatal(r)
			}
		})
	}
}

func TestRetireRefuseIncompleteInputs(t *testing.T) {
	for _, name := range []string{"invalid", "remnant", "unknown", "missing catalog", "linked catalog", "writable", "hard link", "empty", "bad link", "alias", "unknown release", "unknown file", "indirect", "journal missing", "journal duplicate", "journal symlink", "journal invalid", "symlink root", "large loss", "state symlink", "corrupt state", "lock"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 4)
			f.run(t, 0)
			f.now = f.now.Add(24 * time.Hour)
			journal := filepath.Join(f.Bridge, "usenet.json")
			switch name {
			case "invalid":
				write(t, f.path(0), "{}")
			case "remnant":
				write(t, filepath.Join(f.Catalog, ".nzb-"+strings.Repeat("X", 26)), "x")
			case "unknown":
				write(t, filepath.Join(f.Catalog, "stray"), "x")
			case "missing catalog":
				f.Catalog = filepath.Join(t.TempDir(), "missing")
				defer func() {
					if _, err := os.Lstat(f.Catalog); !os.IsNotExist(err) {
						t.Fatal("recreated missing catalog")
					}
				}()
			case "linked catalog":
				d := filepath.Join(t.TempDir(), "alias")
				must(t, os.Symlink(f.Catalog, d))
				f.Catalog = d
			case "writable":
				must(t, os.Chmod(f.Catalog, 0777))
			case "hard link":
				must(t, os.Link(f.path(3), filepath.Join(t.TempDir(), "other")))
			case "empty":
				f.Library = t.TempDir()
			case "bad link":
				must(t, os.Symlink("/unknown/path", f.link(5)))
			case "alias":
				must(t, os.Symlink("/virtual/other/../usenet/"+f.ids[3]+"/video.mkv", f.link(5)))
			case "unknown release":
				must(t, os.Symlink(f.TargetPrefix+"/"+strings.Repeat("a", 64)+"/video.mkv", f.link(5)))
			case "unknown file":
				must(t, os.Symlink(f.target(3)+"0", f.link(5)))
			case "indirect":
				must(t, os.Symlink(f.link(0), f.link(5)))
			case "journal missing":
				must(t, os.Remove(journal))
			case "journal duplicate":
				write(t, filepath.Join(f.Bridge, "usenet-manifests.json"), `{"version":1,"jobs":{"x":{}},"jobs":{}}`)
			case "journal symlink":
				must(t, os.Rename(journal, journal+".other"))
				must(t, os.Symlink(journal+".other", journal))
			case "journal invalid":
				write(t, journal, "null")
			case "symlink root":
				link := filepath.Join(t.TempDir(), "root")
				must(t, os.Symlink(f.Library, link))
				f.Library = link
			case "large loss":
				must(t, os.Remove(f.link(2)))
			case "state symlink":
				p := filepath.Join(f.Catalog, ".retirement")
				must(t, os.Rename(p, p+".old"))
				must(t, os.Symlink(p+".old", p))
			case "corrupt state":
				write(t, filepath.Join(f.Catalog, ".retirement", "state.json"), "{}")
			case "lock":
				lock, err := LockDaemon(f.Catalog)
				must(t, err)
				defer func() { _ = lock.Close() }()
			}
			f.fail(t)
			if name != "missing catalog" {
				if _, err := os.Lstat(f.path(3)); err != nil {
					t.Fatal("unsafe run moved manifest")
				}
			}
		})
	}
}

func TestRetireRecheckChanges(t *testing.T) {
	for _, name := range []string{"link", "journal", "staging", "catalog", "manifest", "collision"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 4)
			f.throughDay13(t)
			change := func() {
				switch name {
				case "link":
					must(t, os.Symlink(f.target(3), f.link(3)))
				case "journal":
					write(t, filepath.Join(f.Bridge, "usenet.json"), `{"pending":{}}`)
				case "staging":
					must(t, os.Rename(f.Staging, f.Staging+".old"))
					must(t, os.Mkdir(f.Staging, 0700))
				case "catalog":
					must(t, os.Rename(f.Catalog, f.Catalog+".old"))
					must(t, os.Mkdir(f.Catalog, 0700))
				case "manifest":
					write(t, f.path(3), "altered")
				case "collision":
					must(t, os.MkdirAll(filepath.Dir(f.held(3)), 0700))
					write(t, f.held(3), "existing")
				}
			}
			if r, err := run(t.Context(), f.Options, f.now.Add(24*time.Hour), change); err == nil || r.Moved.Count != 0 {
				t.Fatalf("changed inventory accepted: %+v %v", r, err)
			}
			if name == "collision" {
				b, err := os.ReadFile(f.held(3))
				must(t, err)
				if string(b) != "existing" {
					t.Fatal("overwritten")
				}
			}
		})
	}
}

func TestRetireDailyCapAndTrend(t *testing.T) {
	f := setup(t, 204)
	must(t, os.Symlink("/virtual/movies/.torrent.mkv", f.link(205)))
	f.run(t, 0)
	f.add(t, 204, true)
	if r := f.run(t, 23*time.Hour); r.GrowthBytesPerDay == nil || *r.GrowthBytesPerDay <= 0 || r.DaysToQuota == nil {
		t.Fatal(r)
	}
	for range 13 {
		f.run(t, 24*time.Hour)
	}
	if r := f.run(t, time.Hour); r.Moved.Count != 50 || r.Eligible.Count != 1 || r.Quarantined.Count != 50 {
		t.Fatal(r)
	}
	if r := f.run(t, time.Hour); r.Moved.Count != 0 || r.Eligible.Count != 1 {
		t.Fatal(r)
	}
	if r := f.run(t, 24*time.Hour); r.Moved.Count != 1 || r.Eligible.Count != 0 || r.Quarantined.Count != 51 {
		t.Fatal(r)
	}
}

func TestRetireResumeAfterInterruptedRename(t *testing.T) {
	f := setup(t, 8)
	f.throughDay13(t)
	f.now = f.now.Add(24 * time.Hour)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var id string
	crash := func() {
		// The pending day and its batch allowance have already been saved.
		// Complete only the first rename. Do not write a success report.
		cat, err := openDirectory(nil, f.Catalog)
		must(t, err)
		defer func() { _ = cat.Close() }()
		state, err := subdir(cat, stateDir, false)
		must(t, err)
		defer func() { _ = state.Close() }()
		l, err := readLedger(state)
		must(t, err)
		if l.Reserved.Count != 2 || l.Absent != nil {
			t.Fatal("reservation not durable")
		}
		id = f.ids[6]
		_, stamp, err := readFile(cat, id+".json", usenet.MaxNZBBytes)
		must(t, err)
		must(t, move(cat, state, id, stamp, false))
		write(t, filepath.Join(f.Catalog, stateDir, ".stub-tmp-"+strings.Repeat("X", 26)), "partial")
		cancel()
	}
	if r, err := run(ctx, f.Options, f.now, crash); err == nil || r.Status != "failed" {
		t.Fatal("reported success after interruption")
	}
	if r := ReadReport(f.Catalog); r == nil || r.Status != "failed" {
		t.Fatal("current report incorrectly shows success")
	}
	if r := f.run(t, 0); r.Quarantined.Count != 1 || r.Eligible.Count != 0 || r.Moved.Count != 0 {
		t.Fatal(r)
	}
	must(t, os.Symlink(f.target(6), f.link(6)))
	f.Mode = "restore"
	f.RestoreID = id
	if r := f.run(t, time.Minute); r.Restored.Count != 1 || r.Referenced.Count != 7 || r.Unlinked.Count != 1 {
		t.Fatal(r)
	}
}
func TestRetireByteCap(t *testing.T) {
	l := ledger{Absent: map[string]absence{"one": {File: stamp{Size: 16 << 20}}, "two": {File: stamp{Size: 16 << 20}}, "extra": {File: stamp{Size: 1}}}}
	if n := len(l.reserve([]string{"one", "two", "extra"})); n != 2 || l.Reserved.Bytes != 32<<20 {
		t.Fatal(n, l.Reserved)
	}
	if n := len(l.reserve([]string{"extra"})); n != 0 {
		t.Fatal(n)
	}
}
func TestRetireRejectChangedCatalogBeforeMoves(t *testing.T) {
	for _, name := range []string{"added", "linked", "hardlink"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 4)
			f.throughDay13(t)
			change := func() {
				switch name {
				case "added":
					write(t, filepath.Join(f.Catalog, "unexpected"), "x")
				case "linked":
					write(t, f.path(0), "changed")
				case "hardlink":
					must(t, os.Link(f.path(1), filepath.Join(t.TempDir(), "other")))
				}
			}
			if r, err := run(t.Context(), f.Options, f.now.Add(24*time.Hour), change); err == nil || r.Moved.Count != 0 {
				t.Fatalf("changed catalog accepted: %+v %v", r, err)
			}
		})
	}
}
func TestRetireReportTrust(t *testing.T) {
	f := setup(t, 4)
	r := f.run(t, 0)
	path := filepath.Join(f.Catalog, stateDir, reportFile)
	body, err := os.ReadFile(path)
	must(t, err)
	if !r.Valid() {
		t.Fatal("valid snapshot rejected")
	}
	for _, bad := range []string{"null", string(body) + "{}", strings.Replace(string(body), "\"ok\"", "\"other\"", 1), strings.Replace(string(body), "\"apply\"", "\"preview\"", 1), strings.Repeat("x", 4097)} {
		write(t, path, bad)
		if ReadReport(f.Catalog) != nil {
			t.Fatal("untrusted snapshot accepted")
		}
	}
	write(t, path, string(body))
	must(t, os.Link(path, filepath.Join(t.TempDir(), "alias")))
	if ReadReport(f.Catalog) != nil {
		t.Fatal("hard-linked report accepted")
	}
}

func TestRetireReadmissionNeverReplacesHeldCopy(t *testing.T) {
	f := setup(t, 4)
	f.throughDay13(t)
	f.run(t, 24*time.Hour)
	held := f.held(3)
	orig, err := os.Stat(held)
	must(t, err)
	data, err := os.ReadFile(held)
	must(t, err)
	write(t, f.path(3), string(data))
	live, err := os.Stat(f.path(3))
	must(t, err)
	f.throughDay13(t)
	if r := f.run(t, 24*time.Hour); r.Moved.Count != 0 || r.Unlinked.Count != 1 || r.Eligible.Count != 0 {
		t.Fatal(r)
	}
	f.Mode = "restore"
	f.RestoreID = f.ids[3]
	f.fail(t)
	for path, want := range map[string]os.FileInfo{held: orig, f.path(3): live} {
		got, err := os.Stat(path)
		must(t, err)
		if !os.SameFile(want, got) {
			t.Fatal("existing manifest replaced")
		}
	}
}

func TestRetireMissingLedgerCannotReuseSuccess(t *testing.T) {
	for _, name := range []string{"missing", "damaged"} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, 4)
			f.run(t, 0)
			path := filepath.Join(f.Catalog, stateDir, stateFile)
			if name == "missing" {
				must(t, os.Remove(path))
			} else {
				write(t, path, "{}")
			}
			f.now = f.now.Add(24 * time.Hour)
			f.fail(t)
			if r := ReadReport(f.Catalog); r == nil || r.Status != "failed" {
				t.Fatal("failed run retained stale success")
			}
			if _, err := os.Stat(f.path(3)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func (f *fixture) ledger(t *testing.T) ledger {
	t.Helper()
	state, err := openDirectory(nil, filepath.Join(f.Catalog, stateDir))
	must(t, err)
	defer func() { _ = state.Close() }()
	l, err := readLedger(state)
	must(t, err)
	return l
}

func TestRetireReadmissionDoesNotBlockBatch(t *testing.T) {
	f := setup(t, 8)
	f.throughDay13(t)
	f.run(t, 24*time.Hour)
	data, err := os.ReadFile(f.held(6))
	must(t, err)
	write(t, f.path(6), string(data))
	f.add(t, 8, false)
	f.throughDay13(t)
	f.Mode = "preview"
	if r := f.run(t, 24*time.Hour); r.Unlinked.Count != 2 || r.Eligible.Count != 1 {
		t.Fatal(r)
	}
	f.Mode = "apply"
	r := f.run(t, 0)
	if r.Moved.Count != 1 || r.Quarantined.Count != 3 || r.Unlinked.Count != 1 || r.Eligible.Count != 0 {
		t.Fatal(r)
	}
	for _, path := range []string{f.path(6), f.held(6), f.held(8)} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if l := f.ledger(t); l.Reserved != r.Moved || len(l.Absent) != 0 {
		t.Fatal("protected ID consumed allowance or aged")
	}
}

func TestRetireRestorePreservesBaseline(t *testing.T) {
	f := setup(t, 12)
	f.throughDay13(t)
	f.run(t, 24*time.Hour)
	for i := range 3 {
		must(t, os.Rename(f.link(i), filepath.Join(f.Staging, fmt.Sprint(i))))
	}
	f.add(t, 12, false)
	f.Mode = "restore"
	f.RestoreID = f.ids[9]
	if r := f.run(t, time.Hour); r.Restored.Count != 1 || r.Eligible.Count != 0 || r.Moved.Count != 0 {
		t.Fatal(r)
	}
	if l := f.ledger(t); l.Baseline != 9 || len(l.Absent) != 0 || l.Reserved.Count != 3 {
		t.Fatal("restore weakened safeguards")
	}
	f.Mode = "apply"
	f.RestoreID = ""
	f.fail(t)
}

func TestRetireHiddenUnknownLinksStopInventory(t *testing.T) {
	for _, staging := range []bool{false, true} {
		f := setup(t, 4)
		root := f.Library
		if staging {
			root = f.Staging
		}
		hidden := filepath.Join(root, ".hidden", "nested")
		must(t, os.MkdirAll(hidden, 0700))
		must(t, os.Symlink("/unknown/alias", filepath.Join(hidden, ".link")))
		f.fail(t)
	}
}

func TestRetireGraceBounds(t *testing.T) {
	f := setup(t, 4)
	snapshot := f.run(t, 0)
	for _, days := range []int{-1, 0, 1, 13, 14, 36500, 36501} {
		f.GraceDays = days
		snapshot.GraceDays = days
		want := days >= 14 && days <= 36500
		if f.Valid() != want || snapshot.Valid() != want {
			t.Errorf("grace %d accepted incorrectly", days)
		}
	}
}

func TestRetireRestoreMultipleRelinked(t *testing.T) {
	f := setup(t, 8)
	f.throughDay13(t)
	r := f.run(t, 24*time.Hour)
	if r.Quarantined.Count != 2 {
		t.Fatal(r)
	}
	for i := 6; i < 8; i++ {
		must(t, os.Symlink(f.target(i), f.link(i)))
	}
	f.fail(t)
	f.Mode = "restore"
	f.RestoreID = f.ids[7]
	must(t, os.Remove(f.link(6)))
	must(t, os.Symlink(f.target(6)+"x", f.link(6)))
	f.fail(t)
	must(t, os.Remove(f.link(6)))
	must(t, os.Symlink(f.target(6), f.link(6)))
	file, err := os.Stat(f.held(7))
	must(t, err)
	f.QuotaBytes = r.Active.Bytes + file.Size()
	if first := f.run(t, time.Hour); first.Active.Count != 7 || first.Active.Bytes != f.QuotaBytes || first.Referenced != first.Active || first.Restored.Count != 1 || first.Quarantined.Count != 1 || first.Eligible.Count != 0 {
		t.Fatal(first)
	}
	if f.ledger(t).Baseline != 7 {
		t.Fatal("counted secondary hold in library baseline")
	}
	f.RestoreID = f.ids[6]
	f.fail(t)
	f.QuotaBytes = r.Active.Bytes + r.Quarantined.Bytes
	if second := f.run(t, time.Hour); second.Active.Count != 8 || second.Active.Bytes != f.QuotaBytes || second.Referenced != second.Active || second.Restored.Count != 1 || second.Quarantined.Count != 0 {
		t.Fatal(second)
	}
}

func TestRetireAllowKnownVirtualSiblingsOnly(t *testing.T) {
	f := setup(t, 4)
	for i, target := range []string{"movies/.hidden.mkv", "movies/show.MP4", "tv/show/season/video.avi", "movies/film.mov", "movies/movie.m4v"} {
		must(t, os.Symlink("/virtual/"+target, f.link(100+i)))
	}
	f.run(t, 0)
	for _, target := range []string{"other/unknown.mkv", "movies/sub/alias.mkv", "movies/.mkv", "movies/movie.txt", "movies/film\t.mkv", "tv/show.mkv", "tv/season/alias.mkv", "tv/show/season/../video.mkv", "tv/show/season/alias.data"} {
		must(t, os.Symlink("/virtual/"+target, f.link(99)))
		f.fail(t)
		must(t, os.Remove(f.link(99)))
	}
}

func TestRetireDepthBound(t *testing.T) {
	f := setup(t, 4)
	path := f.Library
	for range 32 {
		path = filepath.Join(path, "x")
	}
	must(t, os.MkdirAll(path, 0700))
	f.run(t, 0)
	must(t, os.Symlink(f.target(3), filepath.Join(path, "deep")))
	f.fail(t)
}

func TestRetireRootIdentity(t *testing.T) {
	f := setup(t, 4)
	lock, err := LockDaemon(f.Catalog)
	must(t, err)
	defer func() { _ = lock.Close() }()
	id, err := fileID(lock)
	must(t, err)
	if !DaemonCurrent(lock) || distinctRoots(id, [3]identity{id, {1, 2}, {1, 3}}) || distinctRoots(id, [3]identity{{1, 1}, {1, 1}, {1, 3}}) {
		t.Fatal("failed directory identity check")
	}
	must(t, os.Rename(f.Catalog, f.Catalog+".old"))
	must(t, os.Mkdir(f.Catalog, 0700))
	if DaemonCurrent(lock) {
		t.Fatal("daemon retained a lock for a replaced catalog")
	}
}

func TestRetireBoundedDirectoryReads(t *testing.T) {
	dir := t.TempDir()
	for i := range 129 {
		write(t, filepath.Join(dir, fmt.Sprint(i)), "x")
	}
	d, err := openDirectory(nil, dir)
	must(t, err)
	defer func() { _ = d.Close() }()
	for _, n := range []int{128, 129} {
		remaining := n
		err := eachName(t.Context(), d, &remaining, func(string) error { return nil })
		if (err == nil) != (n == 129) || remaining != 0 {
			t.Fatal(n, err, remaining)
		}
	}
}
func TestRetireRefuseSubmount(t *testing.T) {
	dev, err := openDirectory(nil, "/dev")
	must(t, err)
	defer func() { _ = dev.Close() }()
	shm, err := openDirectory(nil, "/dev/shm")
	if err != nil {
		t.Skip("no shared memory mount")
	}
	defer func() { _ = shm.Close() }()
	a, err := fileID(dev)
	must(t, err)
	b, err := fileID(shm)
	must(t, err)
	if a.Device == b.Device {
		t.Skip("no separate shared memory mount")
	}
	if child, err := openDirectory(dev, "shm"); err == nil {
		_ = child.Close()
		t.Fatal("crossed nested mount")
	}
}

func TestRetireRestoreCaps(t *testing.T) {
	if !canRestore(65535, 90, 10, 100) || canRestore(65536, 90, 10, 100) || canRestore(2, 90, 11, 100) {
		t.Fatal("restore exceeded manifest or byte cap")
	}
}

func TestRetireTargetBudget(t *testing.T) {
	path := t.TempDir()
	target := "/virtual/movies/.hidden.mp4"
	must(t, os.Symlink(target, filepath.Join(path, ".video")))
	d, err := openDirectory(nil, path)
	must(t, err)
	defer func() { _ = d.Close() }()
	for _, budget := range []int{len(target) - 1, len(target)} {
		remaining := budget
		_, err := walkLinks(t.Context(), d, "/virtual/usenet", nil, nil, &remaining)
		if (err == nil) != (budget == len(target)) || err == nil && remaining != 0 {
			t.Fatal(budget, err)
		}
	}
}

func TestRetireLedgerCountBound(t *testing.T) {
	var body strings.Builder
	body.WriteByte('{')
	for i := range 16384 {
		if i != 0 {
			body.WriteByte(',')
		}
		fmt.Fprintf(&body, `"%064x":{}`, i)
	}
	var records observations
	must(t, json.Unmarshal([]byte(body.String()+"}"), &records))
	fmt.Fprintf(&body, `,"%064x":{}}`, 16384)
	if json.Unmarshal([]byte(body.String()), &records) == nil {
		t.Fatal("ledger grew past the mass-loss threshold")
	}
}

// An O_PATH descriptor still allows rooted atomic publication through
// /proc/self/fd, but the explicit directory sync fails after the rename.
func TestRetireReportSyncFailure(t *testing.T) {
	for _, mode := range []string{"apply", "restore", "rebind"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t, 4)
			snapshot := f.run(t, 0)
			snapshot.Mode = mode
			if mode == "restore" {
				snapshot.Restored = Total{1, 1}
			}
			if !snapshot.Valid() {
				t.Fatal("invalid fixture")
			}
			state, err := openAt(nil, filepath.Join(f.Catalog, stateDir), unix.O_PATH|unix.O_DIRECTORY)
			must(t, err)
			defer func() { _ = state.Close() }()
			err = publishReport(state, snapshot)
			if !errors.Is(err, unix.EBADF) {
				t.Fatalf("expected post-rename sync error, got %v", err)
			}
			// The replacement also reached rename but could not sync. Both
			// errors must survive even though the failed marker is readable.
			joined, ok := err.(interface{ Unwrap() []error })
			if !ok || len(joined.Unwrap()) != 2 || !errors.Is(joined.Unwrap()[1], unix.EBADF) {
				t.Fatal("lost recovery error")
			}
			got := ReadReport(f.Catalog)
			if got == nil || got.Status != "failed" || got.Mode != mode || got.AsOf != snapshot.AsOf {
				t.Fatalf("visible after failed publication: %+v", got)
			}
		})
	}
}
