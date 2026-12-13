package library

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileActionPreviewAndDispatch(t *testing.T) {
	const hash = "0123456789abcdef0123456789abcdef01234567"
	for _, action := range []string{FileRetryWarmup, FileEvictCache, FileRepair} {
		t.Run(action, func(t *testing.T) {
			movies := filepath.Join(t.TempDir(), "movies")
			if err := os.Mkdir(movies, 0755); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(movies, "film.mkv")
			probed, executed := 0, 0
			allowProbe, auth := false, true
			files := []TorrentFile{{Index: 1, Length: 100}, {Index: 2, Path: "pack/film.mkv", Length: 1234}}
			m := New(Config{
				MoviesDir: movies, GoStormURL: "http://example.test",
				StoredFiles: func(h string) []TorrentFile {
					if h != hash {
						t.Errorf("looked up %q", h)
					}
					return files
				},
				FileActions: FileActionHooks{
					RepairProbe: func(_ context.Context, item Item) ProbeResult {
						probed++
						if item.FileIndex != 2 || item.Hash != hash || item.Size != 1234 || item.Path != "pack/film.mkv" {
							t.Errorf("unexpected probe %+v", item)
						}
						if allowProbe {
							return ProbeResult{Outcome: "served", Reason: "verified"}
						}
						return ProbeResult{Outcome: "inconclusive"}
					},
					ScopedAuth: func() bool { return auth },
					Open:       func(string, int) bool { return false },
					Invalidate: func(invalidated string) {
						executed++
						if invalidated != path {
							t.Errorf("invalidated %q", invalidated)
						}
					},
					Retry: func(h string, index int, size int64, execute bool) string {
						if h != hash || index != 1 || size != 1234 {
							t.Errorf("unexpected retry %s/%d (%d)", h, index, size)
						}
						if execute {
							executed++
						}
						return ""
					},
					Evict: func(h string, index int, execute bool) (int64, string) {
						if h != hash || index != 1 {
							t.Errorf("unexpected eviction %s/%d", h, index)
						}
						if execute {
							executed++
						}
						return 4096, ""
					},
				},
			})
			if err := WriteStub(path, m.streamURL(hash, 1), 1234, hash, "tt1234567"); err != nil {
				t.Fatal(err)
			}
			h := NewHandler(m)
			send := func(route string, body fileActionRequest, want int) *httptest.ResponseRecorder {
				t.Helper()
				raw, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				rec := httptest.NewRecorder()
				h.FileAction(route)(rec, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(raw))))
				if rec.Code != want {
					t.Fatalf("status %d, want %d: %s", rec.Code, want, rec.Body)
				}
				return rec
			}
			req := fileActionRequest{Action: action, Hash: hash, FileIndex: 1, Path: "movies/film.mkv"}
			readPreview := func() fileActionPreview {
				t.Helper()
				var p fileActionPreview
				if err := json.Unmarshal(send("", req, 200).Body.Bytes(), &p); err != nil {
					t.Fatal(err)
				}
				return p
			}
			p := readPreview()
			if !p.Eligible || len(p.PreviewID) != 64 || p.PreviewID != readPreview().PreviewID || executed != 0 || probed != 0 {
				t.Fatalf("invalid or active preview %+v, executed=%d probed=%d", p, executed, probed)
			}
			dispatch := req
			dispatch.Action, dispatch.PreviewID = "", strings.Repeat("0", 64)
			send(action, dispatch, 409)
			auth = false
			dispatch.PreviewID = p.PreviewID
			send(action, dispatch, 403)
			auth = true
			if action == FileRepair {
				// The existing GETs expose a broken index, which is the identity
				// the action needs before proposing a different positive index.
				for _, endpoint := range []struct {
					path   string
					handle http.HandlerFunc
				}{
					{"/api/library/file?hash=" + hash + "&file_index=1", h.File},
					{"/api/library/list?type=movies", h.List},
				} {
					rec := httptest.NewRecorder()
					endpoint.handle(rec, httptest.NewRequest(http.MethodGet, endpoint.path, nil))
					if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"file_index":1`) {
						t.Fatalf("cannot look up stale index at %s: %d %s", endpoint.path, rec.Code, rec.Body)
					}
				}
				files[1].Path = "pack/different.episode.mkv"
				if bad := readPreview(); bad.Eligible || bad.Reason != "replacement_name_unverified" {
					t.Fatalf("same-sized unrelated file accepted: %+v", bad)
				}
				send(action, dispatch, 409)
				if probed != 0 {
					t.Fatal("unproven candidate reached probe")
				}
				files[1].Path = "pack/film.mkv"
				files = append(files, TorrentFile{Index: 3, Path: "alternate/film.mkv", Length: 1234})
				if bad := readPreview(); bad.Eligible || bad.Reason != "ambiguous_replacement" {
					t.Fatalf("ambiguous candidate accepted: %+v", bad)
				}
				files = files[:2]
				send(action, dispatch, 409)
				old, err := readStub(path)
				if err != nil || old.FileIndex != 1 || executed != 0 || probed != 1 {
					t.Fatalf("failed probe changed stub: %+v %v", old, err)
				}
				allowProbe = true
			}
			send(action, dispatch, 200)
			if executed != 1 {
				t.Fatalf("executed=%d", executed)
			}
			if action == FileRepair {
				fixed, err := readStub(path)
				if err != nil || fixed.FileIndex != 2 || fixed.Hash != hash || fixed.Size != 1234 || fixed.IMDB != "tt1234567" || probed != 2 {
					t.Fatalf("unexpected repaired stub %+v %v", fixed, err)
				}
				send(action, dispatch, 409)
			}
		})
	}
}
