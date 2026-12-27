package library

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestListBenchmarkFixture(t *testing.T) {
	for _, kind := range []string{"movies", "tv"} {
		t.Run(kind, func(t *testing.T) {
			const n = 21 // cross a season boundary and a show boundary
			m := listFixture(t, kind, n)
			rec := httptest.NewRecorder()
			NewHandler(m).List(rec, httptest.NewRequest(http.MethodGet, "/api/library/list?type="+kind, nil))
			var items []Item
			if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusOK || len(items) != n {
				t.Fatalf("status %d, got %d items, want %d", rec.Code, len(items), n)
			}
			for i, it := range items {
				if len(it.Hash) != 40 || it.Size == 0 || it.FusePath == "" || it.Linked == nil || !*it.Linked || it.WarmPolicy != WarmNormal {
					t.Fatalf("item %d missing parsed stub fields", i)
				}
				if kind == "tv" && (it.Season != 1+i/10%2 || it.Episode != 1+i%10 || it.FileIndex != it.Episode) {
					t.Fatalf("unexpected season, episode or index at %d", i)
				}
			}
		})
	}
}

// listFixture writes the normal JSON stub format to temporary storage.
// Movies are flat. Each show has two ten-episode season packs.
func listFixture(t testing.TB, kind string, n int) *Manager {
	t.Helper()
	root := t.TempDir()
	linked := make(map[string]struct{}, n)
	m := New(Config{
		MoviesDir: filepath.Join(root, "movies"), TVDir: filepath.Join(root, "tv"),
		GoStormURL: "http://engine.invalid", WarmPolicies: &WarmPolicies{},
		Linked: func() map[string]struct{} { return linked },
	})
	for i := range n {
		dir, release, index := m.cfg.MoviesDir, i+1, 1
		name := fmt.Sprintf("Movie_%05d_2020_1080p_%08x.mkv", i, release)
		if kind == "tv" {
			show, season := fmt.Sprintf("Series_%05d", i/20), 1+i/10%2
			dir = filepath.Join(m.cfg.TVDir, show, fmt.Sprintf("Season.%02d", season))
			release, index = 1+i/10, 1+i%10
			name = fmt.Sprintf("%s_S%02dE%02d_1080p_%08x.mkv", show, season, index, release)
		}
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		hash := fmt.Sprintf("%040x", release)
		data, err := encodeStub(m.streamURL(hash, index), 2<<30, hash, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		linked[name] = struct{}{}
	}
	return m
}

// BenchmarkLibraryList measures repeated full walks of unchanged stubs.
// Handler includes the walk and JSON encoding. Reuse the response buffer
// to exclude recorder growth, and verify the wire result outside the timer.
func BenchmarkLibraryList(b *testing.B) {
	for _, kind := range []string{"movies", "tv"} {
		for _, n := range []int{100, 1000, 10000} {
			b.Run(fmt.Sprintf("%s/%d", kind, n), func(b *testing.B) {
				m := listFixture(b, kind, n)
				b.Run("Manager", func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						items, err := m.List(kind)
						if err != nil || len(items) != n {
							b.Fatalf("got %d items, want %d, err %v", len(items), n, err)
						}
					}
				})
				b.Run("Handler", func(b *testing.B) {
					h := NewHandler(m)
					req := httptest.NewRequest(http.MethodGet, "/api/library/list?type="+kind, nil)
					first := httptest.NewRecorder()
					h.List(first, req)
					var items []Item
					if err := json.Unmarshal(first.Body.Bytes(), &items); err != nil || len(items) != n {
						b.Fatalf("got %d items, want %d, err %v", len(items), n, err)
					}
					size := first.Body.Len()
					b.ReportAllocs()
					for b.Loop() {
						rec := httptest.NewRecorder()
						rec.Body = first.Body
						rec.Body.Reset()
						h.List(rec, req)
						if rec.Code != http.StatusOK || rec.Body.Len() != size {
							b.Fatalf("status %d, response %d bytes, want %d", rec.Code, rec.Body.Len(), size)
						}
					}
					b.ReportMetric(float64(size), "response-B/op")
				})
			})
		}
	}
}

// BenchmarkLibraryListEvidence measures the HTTP handler with the longest
// valid combination of evidence labels on every synthetic stub. The callback
// isolates list and encoding costs from daemon cache activity. The body limit
// applies to these fixtures only. Longer real paths can still exceed it.
func BenchmarkLibraryListEvidence(b *testing.B) {
	for _, kind := range []string{"movies", "tv"} {
		for _, n := range []int{10000, 50000} {
			b.Run(fmt.Sprintf("%s/%d/Handler", kind, n), func(b *testing.B) {
				m := listFixture(b, kind, n)
				h := NewHandler(m)
				req := httptest.NewRequest(http.MethodGet, "/api/library/list?type="+kind, nil)
				first := httptest.NewRecorder()
				h.List(first, req)
				base := first.Body.Len()
				want := ListEvidence{Windows: "complete", Readability: "warmed", ReadAge: "under_day"}
				m.cfg.ListEvidence = func(string, int, int64) ListEvidence { return want }
				first.Body.Reset()
				h.List(first, req)
				size := first.Body.Len()
				var items []Item
				if err := json.Unmarshal(first.Body.Bytes(), &items); err != nil || len(items) != n || size <= base || size > 32<<20 {
					b.Fatalf("got %d items in %d bytes (base %d), err %v", len(items), size, base, err)
				}
				for i, item := range items {
					if item.ListEvidence == nil || *item.ListEvidence != want {
						b.Fatalf("missing evidence at row %d", i)
					}
				}
				b.ReportAllocs()
				for b.Loop() {
					rec := httptest.NewRecorder()
					rec.Body = first.Body
					rec.Body.Reset()
					h.List(rec, req)
					if rec.Code != http.StatusOK || rec.Body.Len() != size {
						b.Fatalf("status %d, response %d bytes, want %d", rec.Code, rec.Body.Len(), size)
					}
				}
				b.ReportMetric(float64(size), "response-B/op")
				b.ReportMetric(float64(size-base)/float64(n), "extra-B/row")
			})
		}
	}
}
