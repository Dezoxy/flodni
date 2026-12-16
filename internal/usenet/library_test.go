package usenet

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

const videoNZB = `<?xml version="1.0"?>
<!DOCTYPE nzb PUBLIC "-//newzBin//DTD NZB 1.1//EN" "fixture.dtd">
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
<head><meta type="title">Ignored</meta></head>
<file subject='[01/01] "test file.mkv" yEnc (1/3)'>
 <groups><group>example</group></groups>
 <segments>
  <segment bytes="123" number="3">c@example.invalid</segment>
  <segment bytes="345" number="1">a@example.invalid</segment>
  <segment bytes="567" number="2">b@example.invalid</segment>
 </segments>
</file>
<file subject="sample.mkv"><segments><segment bytes="9" number="1">d@example.invalid</segment></segments></file>
</nzb>`

type stubSource struct {
	mu       sync.Mutex
	calls    []string
	articles map[string]Article
	checks   [][]string
	check    func(context.Context, []string) error
}

func (s *stubSource) CheckAvailable(ctx context.Context, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.checks = append(s.checks, slices.Clone(ids))
	if s.check != nil {
		return s.check(ctx, ids)
	}
	return ctx.Err()
}

func (s *stubSource) Fetch(_ context.Context, id string) (Article, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, id)
	a, ok := s.articles[id]
	if !ok {
		return Article{}, io.ErrUnexpectedEOF
	}
	return a, nil
}

func articleFixture() *stubSource {
	return &stubSource{articles: map[string]Article{
		"a@example.invalid": {Size: 10, Part: 1, Total: 3, Data: []byte("\x1a\x45\xdf\xa3")},
		"b@example.invalid": {Size: 10, Begin: 4, Part: 2, Total: 3, Data: []byte("abcd")},
		"c@example.invalid": {Size: 10, Begin: 8, Part: 3, Total: 3, Data: []byte("ef")},
	}}
}

func TestLibraryAvailability(t *testing.T) {
	for _, kind := range []string{"direct", "stored archive"} {
		t.Run(kind, func(t *testing.T) {
			s, nzb, middle := articleFixture(), []byte(videoNZB), "b@example.invalid"
			if kind == "stored archive" {
				_, volumes := fixtureVolumes()
				s, nzb = fixtureVolumeNZB(volumes)
				middle = "2-3@test"
			}
			dir := t.TempDir()
			l, err := Open(dir, s)
			if err != nil {
				t.Fatal(err)
			}
			missing := func(_ context.Context, ids []string) error {
				if slices.Contains(ids, middle) {
					return ErrUnsupported
				}
				return nil
			}
			s.check = missing
			if r, err := l.Add(t.Context(), nzb); r != nil || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("missing interior article: release %v, error %v", r, err)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 || len(l.List()) != 0 || l.used != 0 {
				t.Fatalf("partial publication: %v, %v", files, err)
			}
			s.check, s.checks = nil, nil
			r, err := l.Add(t.Context(), nzb)
			if err != nil {
				t.Fatal(err)
			}
			// Include both probed endpoints and all interior IDs, excluding
			// the unselected sample in videoNZB.
			if len(s.checks) != 1 || len(s.checks[0]) != len(s.articles) {
				t.Fatalf("availability checks: %v", s.checks)
			}
			for id := range s.articles {
				if !slices.Contains(s.checks[0], id) {
					t.Fatalf("availability missed %s", id)
				}
			}
			s.check = missing
			if again, err := l.Add(t.Context(), nzb); again != nil || !errors.Is(err, ErrUnsupported) || l.Get(r.ID) != r {
				t.Fatalf("failed reimport changed the previous release: %v, %v", again, err)
			}
			s.checks = nil
			l, err = Open(dir, s)
			if err != nil || l.Get(r.ID) == nil {
				t.Fatalf("restart after failed reimport: %v", err)
			}
			if _, err := l.ReadAt(t.Context(), l.Get(r.ID).Files[0], make([]byte, 1), 0); err != nil || len(s.checks) != 0 {
				t.Fatalf("restart or read checked availability: %v, %v", s.checks, err)
			}
		})
	}
}

func TestLibraryAvailabilityFailure(t *testing.T) {
	s := articleFixture()
	dir := t.TempDir()
	l, err := Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	s.check = func(context.Context, []string) error { return io.ErrUnexpectedEOF }
	if _, err := l.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, ErrUnsupported) {
		t.Fatalf("transient failure: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.check = func(context.Context, []string) error {
		cancel()
		return nil
	}
	if _, err := l.Add(ctx, []byte(videoNZB)); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation during availability check: %v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 || len(l.List()) != 0 || l.used != 0 {
		t.Fatalf("partial publication: %v, %v", files, err)
	}
}

func TestLibraryRecheck(t *testing.T) {
	for _, kind := range []string{"direct", "stored archive"} {
		t.Run(kind, func(t *testing.T) {
			s, nzb := articleFixture(), []byte(videoNZB)
			if kind == "stored archive" {
				_, volumes := fixtureVolumes()
				s, nzb = fixtureVolumeNZB(volumes)
			}
			dir := t.TempDir()
			l, err := Open(dir, s)
			if err != nil {
				t.Fatal(err)
			}
			if err := l.Recheck(t.Context(), "unknown"); err != os.ErrNotExist || len(s.checks) != 0 {
				t.Fatalf("unknown release: %v, checks %v", err, s.checks)
			}
			r, err := l.Add(t.Context(), nzb)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, r.ID+".json")
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			want, used := s.checks[0], l.used
			s.calls = nil
			for _, outcome := range []error{nil, ErrUnsupported, io.ErrUnexpectedEOF} {
				s.checks = nil
				s.check = func(context.Context, []string) error { return outcome }
				if got := l.Recheck(t.Context(), r.ID); got != outcome {
					t.Fatalf("recheck: got %v, want %v", got, outcome)
				}
				if len(s.checks) != 1 || !slices.Equal(s.checks[0], want) || len(s.calls) != 0 {
					t.Fatalf("recheck: checks %v, body fetches %v", s.checks, s.calls)
				}
				after, err := os.Stat(path)
				if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) ||
					l.Get(r.ID) != r || l.used != used || len(l.List()) != 1 {
					t.Fatalf("recheck changed the catalog: %v", err)
				}
			}
		})
	}
}

func TestLibrarySeekAndRestart(t *testing.T) {
	dir := t.TempDir()
	s := articleFixture()
	l, err := Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.Add(t.Context(), []byte(videoNZB))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.ID) != 64 || len(r.Files) != 1 || r.Files[0].Name != "test file.mkv" || r.Files[0].Size != 10 || strings.Join(s.calls, ",") != "a@example.invalid,c@example.invalid" {
		t.Fatalf("unexpected release %+v or probes %v", r, s.calls)
	}
	j, err := json.Marshal(r)
	if err != nil || strings.Contains(string(j), "@") {
		t.Fatal("exposed article IDs", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatal(err, entries)
	}
	st, err := entries[0].Info()
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal(err, st)
	}
	l, err = Open(dir, s)
	if err != nil || len(l.List()) != 1 || l.Get(r.ID) == nil || len(s.calls) != 2 {
		t.Fatal("restart", err)
	}
	file := l.Get(r.ID).Files[0]
	for _, tc := range []struct {
		off  int64
		n    int
		want string
		err  error
	}{
		{8, 2, "ef", nil}, {3, 6, "\xa3abcde", nil}, {5, 12, "bcdef", io.EOF}, {10, 1, "", io.EOF}, {11, 0, "", nil},
	} {
		buf := make([]byte, tc.n)
		n, err := l.ReadAt(t.Context(), file, buf, tc.off)
		if !errors.Is(err, tc.err) || string(buf[:n]) != tc.want {
			t.Fatalf("at %d got %q %v", tc.off, buf[:n], err)
		}
	}
	if _, err = l.ReadAt(t.Context(), file, make([]byte, 1), -1); err == nil {
		t.Fatal("negative offset")
	}
	s.articles["b@example.invalid"] = s.articles["a@example.invalid"]
	if n, err := l.ReadAt(t.Context(), file, make([]byte, 5), 0); n != 4 || err == nil {
		t.Fatal("wrong article accepted", n, err)
	}
	if err = os.WriteFile(filepath.Join(dir, entries[0].Name()), []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	if reopened, err := Open(dir, s); err != nil || len(reopened.List()) != 0 || reopened.Status().Invalid != 1 {
		t.Fatalf("corrupt manifest should be skipped on restart: %v, %v", reopened, err)
	}
}

func TestLibraryRejectBeforeProbe(t *testing.T) {
	s := articleFixture()
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		old, new string
		want     error
	}{
		{`bytes="123"`, `bytes="-1"`, ErrInvalidNZB},
		{`number="2"`, `number="2" number="3"`, ErrInvalidNZB},
		{"c@example.invalid", "c@example.invalid<bad/>", ErrInvalidNZB},
		{"</nzb>", "", ErrInvalidNZB}, {"</nzb>", "</nzb><nzb/>", ErrInvalidNZB},
		{"test file.mkv", "../test.mkv", ErrInvalidNZB}, {"test file.mkv", "test.rar", ErrUnsupported},
		{"title", "password", ErrUnsupported}, {`number="2"`, `number="3"`, ErrInvalidNZB},
		{`number="1"`, `number="4"`, ErrInvalidNZB}, {"b@example.invalid", "bad&#13;id@example.invalid", ErrInvalidNZB},
		{"b@example.invalid", "a@example.invalid", ErrInvalidNZB}, {"sample.mkv", "test file.mkv", ErrInvalidNZB},
	} {
		_, err := l.Add(t.Context(), []byte(strings.Replace(videoNZB, tc.old, tc.new, 1)))
		if !errors.Is(err, tc.want) {
			t.Errorf("%q => %q: %v", tc.old, tc.new, err)
		}
	}
	if _, err = l.Add(t.Context(), make([]byte, MaxNZBBytes+1)); !errors.Is(err, ErrInvalidNZB) {
		t.Error(err)
	}
	if len(s.calls) != 0 || len(l.List()) != 0 {
		t.Fatal("malformed input reached source")
	}
}

func TestLibraryRejectBeforePublish(t *testing.T) {
	s := articleFixture()
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		bad    Article
		reason Reason
	}{
		{Article{Size: 10, Part: 1, Data: []byte("RAR!")}, reasonBoundaryVideo},
		{Article{Size: 10, Part: 1, Data: []byte("\x1a\x45\xdf\xa3"), Total: 4}, reasonBoundaryGeometry},
		{Article{Size: 12, Part: 1, Data: []byte("\x1a\x45\xdf\xa3")}, reasonBoundaryGeometry},
	} {
		s.articles["a@example.invalid"] = tc.bad
		if _, err = l.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, ErrUnsupported) || RejectionReason(err) != tc.reason {
			t.Errorf("error = %v, reason = %q, want %q", err, RejectionReason(err), tc.reason)
		}
	}
	if len(s.checks) != 0 {
		t.Fatalf("unsupported files reached the availability check: %v", s.checks)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = l.Add(ctx, []byte(videoNZB)); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	l.used = l.limit
	s.articles["a@example.invalid"] = articleFixture().articles["a@example.invalid"]
	if _, err = l.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, ErrCatalogFull) {
		t.Error(err)
	}
	delete(s.articles, "a@example.invalid")
	if _, err = l.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Error(err)
	}
	if len(l.List()) != 0 {
		t.Fatal("bad probe published")
	}
}

func TestLibraryConcurrentAdd(t *testing.T) {
	s := articleFixture()
	s.articles["a@example.invalid"] = Article{Data: []byte("1234ftyp"), Part: 1, Size: 8}
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			r, err := l.Add(t.Context(), []byte(`<nzb><file subject="a.mp4"><segments><segment number="1">a@example.invalid</segment></segments></file></nzb>`))
			if err != nil || l.Get(r.ID) == nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(l.List()) != 1 {
		t.Fatal("duplicate releases")
	}
}

func TestLibraryQuotedNameAndSingleByteTail(t *testing.T) {
	dir := t.TempDir()
	s := articleFixture()
	for id, a := range s.articles {
		a.Size = 9
		if a.Part == 3 {
			a.Data = a.Data[:1]
		}
		s.articles[id] = a
	}
	l, err := Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	nzb := strings.Replace(videoNZB, "test file.mkv", "test yenc video.mkv", 1)
	r, err := l.Add(t.Context(), []byte(nzb))
	if err != nil {
		t.Fatal(err)
	}
	l, err = Open(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	f := l.Get(r.ID).Files[0]
	if f.Name != "test yenc video.mkv" {
		t.Fatal("truncated name", f.Name)
	}
	b := make([]byte, 1)
	if n, err := l.ReadAt(t.Context(), f, b, 8); n != 1 || err != nil || b[0] != 'e' {
		t.Fatalf("tail read %d %v %q", n, err, b)
	}
}

func TestLibraryCanonicalPack(t *testing.T) {
	s := articleFixture()
	s.articles["d@example.invalid"] = Article{Data: []byte("1234ftyp"), Part: 1, Size: 8}
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	input := strings.Replace(videoNZB, "sample.mkv", "intro.mp4", 1)
	first, err := l.Add(t.Context(), []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Files) != 2 || first.Files[0].Name != "intro.mp4" {
		t.Fatalf("files %v", first.Files)
	}
	if len(s.checks) != 1 || strings.Join(s.checks[0], ",") != "d@example.invalid,a@example.invalid,b@example.invalid,c@example.invalid" {
		t.Fatalf("incomplete pack check: %v", s.checks)
	}
	start, split, end := strings.Index(input, "<file "), strings.LastIndex(input, "<file "), strings.Index(input, "</nzb>")
	reordered := input[:start] + input[split:end] + input[start:split] + input[end:]
	second, err := l.Add(t.Context(), []byte(reordered))
	if err != nil || second.ID != first.ID || len(l.List()) != 1 {
		t.Fatal("pack identity depends on NZB order", err)
	}
}

func TestLibraryRejectMixedArchivesBeforeProbe(t *testing.T) {
	s := articleFixture()
	l, err := Open(t.TempDir(), s)
	if err != nil {
		t.Fatal(err)
	}
	for _, subject := range []string{"main.rar", "main.part01.RAR", "main.r00", "main.R99", "main.7z", "main.zip", "main.Z01", "main.7z.001", "main.zip.002", "main.001", "[2/2] &quot;main.part1.rar&quot; yEnc (1/3)"} {
		input := strings.Replace(videoNZB, "sample.mkv", subject, 1)
		if _, err := l.Add(t.Context(), []byte(input)); !errors.Is(err, ErrUnsupported) {
			t.Errorf("mixed archive %q: %v", subject, err)
		}
	}
	if len(s.calls) != 0 || len(l.List()) != 0 {
		t.Fatal("mixed archive reached the provider or catalog")
	}
	for _, extra := range []string{"main.rar.par2", "main.vol00+01.par2", "main.nfo", "main.sfv"} {
		input := strings.Replace(videoNZB, "sample.mkv", extra, 1)
		if _, err := l.Add(t.Context(), []byte(input)); err != nil {
			t.Errorf("sidecar %q: %v", extra, err)
		}
	}
}
