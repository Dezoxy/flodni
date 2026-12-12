package library

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"flodni/internal/metadb"
)

// A symlinked directory under the media directories must not carry a removal
// out of them: the check is on where the parent really is, not on the spelling.

// rmScenario is one remove request laid out on disk by its setup.
type rmScenario struct {
	req     string   // the path as the client sends it
	lexical string   // the cleaned absolute spelling the registry keys on
	gone    string   // must not exist (Lstat) after a removal
	kept    []string // must still exist (Lstat) whatever the outcome
}

func rmStub(t *testing.T, e *charEnv, path string) {
	t.Helper()
	if err := WriteStub(path, e.m.streamURL(charHash, 1), 1000, charHash, ""); err != nil {
		t.Fatal(err)
	}
}

func rmMkdir(t *testing.T, dirs ...string) {
	t.Helper()
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func rmLink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func lexists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestRemoveRefusesPathsThatLeaveTheMediaDirsThroughSymlinks(t *testing.T) {
	tests := []struct {
		name   string
		status int // 0 means the stub is removed
		setup  func(t *testing.T, e *charEnv, outside string) rmScenario
	}{
		{"symlinked dir to outside, file exists", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "linkdir"))
				rmStub(t, e, filepath.Join(outside, "a.mkv"))
				p := filepath.Join(e.movies, "linkdir", "a.mkv")
				return rmScenario{req: p, lexical: p, kept: []string{filepath.Join(outside, "a.mkv")}}
			}},
		{"symlinked dir to outside, file missing", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "linkdir"))
				p := filepath.Join(e.movies, "linkdir", "a.mkv")
				return rmScenario{req: p, lexical: p}
			}},
		{"nested below a symlinked dir", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "linkdir"))
				rmStub(t, e, filepath.Join(outside, "sub", "a.mkv"))
				p := filepath.Join(e.movies, "linkdir", "sub", "a.mkv")
				return rmScenario{req: p, lexical: p, kept: []string{filepath.Join(outside, "sub", "a.mkv")}}
			}},
		{"relative to a media dir", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "linkdir"))
				rmStub(t, e, filepath.Join(outside, "a.mkv"))
				return rmScenario{req: "linkdir/a.mkv", lexical: filepath.Join(e.movies, "linkdir", "a.mkv"),
					kept: []string{filepath.Join(outside, "a.mkv")}}
			}},
		{"fuse_path form", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "linkdir"))
				rmStub(t, e, filepath.Join(outside, "a.mkv"))
				return rmScenario{req: "movies/linkdir/a.mkv", lexical: filepath.Join(e.movies, "linkdir", "a.mkv"),
					kept: []string{filepath.Join(outside, "a.mkv")}}
			}},
		{"symlink loop as the parent", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, filepath.Join(e.movies, "loop2"), filepath.Join(e.movies, "loop"))
				rmLink(t, filepath.Join(e.movies, "loop"), filepath.Join(e.movies, "loop2"))
				p := filepath.Join(e.movies, "loop", "a.mkv")
				return rmScenario{req: p, lexical: p}
			}},
		{"missing parent directory", http.StatusNotFound,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				p := filepath.Join(e.movies, "nodir", "a.mkv")
				return rmScenario{req: p, lexical: p}
			}},
		{"dangling symlink as the parent", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, filepath.Join(outside, "gone"), filepath.Join(e.movies, "dangling"))
				p := filepath.Join(e.movies, "dangling", "a.mkv")
				return rmScenario{req: p, lexical: p}
			}},
		{"dangling symlink with a child directory", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, filepath.Join(outside, "gone"), filepath.Join(e.movies, "dangling"))
				p := filepath.Join(e.movies, "dangling", "sub", "a.mkv")
				return rmScenario{req: p, lexical: p}
			}},
		{"missing dir behind a symlink to outside", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "link"))
				p := filepath.Join(e.movies, "link", "nosuchdir", "a.mkv")
				return rmScenario{req: p, lexical: p}
			}},
		{"nested missing dirs behind a symlink to outside", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "link"))
				p := filepath.Join(e.movies, "link", "nosuchdir", "deeper", "a.mkv")
				return rmScenario{req: p, lexical: p}
			}},
		{"outside file used as a directory", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.movies, "link"))
				if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(e.movies, "link", "file.txt", "a.mkv")
				return rmScenario{req: p, lexical: p, kept: []string{filepath.Join(outside, "file.txt")}}
			}},
		{"inside file used as a directory", http.StatusNotFound,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.tv)
				rmStub(t, e, filepath.Join(e.movies, "f.mkv"))
				p := filepath.Join(e.movies, "f.mkv", "a.mkv")
				return rmScenario{req: p, lexical: p, kept: []string{filepath.Join(e.movies, "f.mkv")}}
			}},
		{"inside file used as a nested directory", http.StatusNotFound,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.tv)
				rmStub(t, e, filepath.Join(e.movies, "f.mkv"))
				p := filepath.Join(e.movies, "f.mkv", "x", "a.mkv")
				return rmScenario{req: p, lexical: p, kept: []string{filepath.Join(e.movies, "f.mkv")}}
			}},
		{"symlink to the parent of the media dirs", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				root := filepath.Dir(e.movies)
				rmStub(t, e, filepath.Join(root, "b.mkv"))
				rmLink(t, root, filepath.Join(e.movies, "up"))
				p := filepath.Join(e.movies, "up", "b.mkv")
				return rmScenario{req: p, lexical: p, kept: []string{filepath.Join(root, "b.mkv")}}
			}},
		{"symlink to a sibling that shares the media dir prefix", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				sib := filepath.Join(filepath.Dir(e.movies), "movies2")
				rmStub(t, e, filepath.Join(sib, "c.mkv"))
				rmLink(t, sib, filepath.Join(e.movies, "sib"))
				p := filepath.Join(e.movies, "sib", "c.mkv")
				return rmScenario{req: p, lexical: p, kept: []string{filepath.Join(sib, "c.mkv")}}
			}},
		{"escape under tv with the movie dir lacking the name", http.StatusBadRequest,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmLink(t, outside, filepath.Join(e.tv, "linkdir"))
				rmStub(t, e, filepath.Join(outside, "a.mkv"))
				return rmScenario{req: "linkdir/a.mkv", lexical: filepath.Join(e.tv, "linkdir", "a.mkv"),
					kept: []string{filepath.Join(outside, "a.mkv")}}
			}},
		{"symlinked dir to another place in the media dirs", 0,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmStub(t, e, filepath.Join(e.movies, "real", "a.mkv"))
				rmLink(t, filepath.Join(e.movies, "real"), filepath.Join(e.movies, "link"))
				p := filepath.Join(e.movies, "link", "a.mkv")
				return rmScenario{req: p, lexical: p, gone: filepath.Join(e.movies, "real", "a.mkv")}
			}},
		{"symlinked dir from movies into tv", 0,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmStub(t, e, filepath.Join(e.tv, "real", "a.mkv"))
				rmLink(t, filepath.Join(e.tv, "real"), filepath.Join(e.movies, "tolink"))
				p := filepath.Join(e.movies, "tolink", "a.mkv")
				return rmScenario{req: p, lexical: p, gone: filepath.Join(e.tv, "real", "a.mkv")}
			}},
		{"media dirs reached through a symlinked root", 0,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, filepath.Join(outside, "movies"), filepath.Join(outside, "tv"))
				root := filepath.Join(filepath.Dir(e.movies), "root")
				rmLink(t, outside, root)
				e.m = New(Config{MoviesDir: filepath.Join(root, "movies"), TVDir: filepath.Join(root, "tv"),
					GoStorm: e.eng, Registry: e.reg, GoStormURL: "http://engine/"})
				rmStub(t, e, filepath.Join(root, "movies", "a.mkv"))
				p := filepath.Join(root, "movies", "a.mkv")
				return rmScenario{req: p, lexical: p, gone: filepath.Join(outside, "movies", "a.mkv")}
			}},
		{"final element is a symlink to outside", 0,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				rmStub(t, e, filepath.Join(outside, "target.mkv"))
				link := filepath.Join(e.movies, "final.mkv")
				rmLink(t, filepath.Join(outside, "target.mkv"), link)
				return rmScenario{req: link, lexical: link, gone: link, kept: []string{filepath.Join(outside, "target.mkv")}}
			}},
		{"final element is a dangling symlink", 0,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				link := filepath.Join(e.movies, "final.mkv")
				rmLink(t, filepath.Join(outside, "missing.mkv"), link)
				return rmScenario{req: link, lexical: link, gone: link}
			}},
		{"final element is a symlink to a directory", 0,
			func(t *testing.T, e *charEnv, outside string) rmScenario {
				rmMkdir(t, e.movies, e.tv)
				target := filepath.Join(outside, "directory")
				rmMkdir(t, target)
				marker := filepath.Join(target, "marker.txt")
				const markerText = "keep this directory intact"
				if err := os.WriteFile(marker, []byte(markerText), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					data, err := os.ReadFile(marker)
					if err != nil || string(data) != markerText {
						t.Errorf("target directory marker = %q, err = %v", data, err)
					}
				})
				link := filepath.Join(e.movies, "final.mkv")
				rmLink(t, target, link)
				return rmScenario{req: link, lexical: link, gone: link, kept: []string{target, marker}}
			}},
		{"a missing tv dir does not stop a movie removal", 0,
			func(t *testing.T, e *charEnv, _ string) rmScenario {
				rmMkdir(t, e.movies)
				p := filepath.Join(e.movies, "a.mkv")
				rmStub(t, e, p)
				return rmScenario{req: p, lexical: p, gone: p}
			}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newCharEnv(t)
			sc := tc.setup(t, e, t.TempDir())
			e.reg.rows["k"] = metadb.EpisodeEntry{EpisodeKey: "k", Hash: charHash, FilePath: sc.lexical}
			before := map[string]metadb.EpisodeEntry{"k": e.reg.rows["k"]}

			resp, err := e.m.Remove(context.Background(), RemoveRequest{Path: sc.req})

			for _, k := range sc.kept {
				if !lexists(k) {
					t.Errorf("%s was deleted", k)
				}
			}
			if tc.status != 0 {
				if err == nil {
					t.Fatalf("removed %v, want status %d", resp.Removed, tc.status)
				}
				if got := statusOf(t, err); got != tc.status {
					t.Fatalf("status = %d (%v), want %d", got, err, tc.status)
				}
				if !reflect.DeepEqual(e.reg.rows, before) {
					t.Errorf("registry changed: %v", e.reg.rows)
				}
				if len(e.eng.removed) != 0 {
					t.Errorf("torrents dropped: %v", e.eng.removed)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(resp.Removed, []string{sc.lexical}) {
				t.Fatalf("removed = %v, want [%s]", resp.Removed, sc.lexical)
			}
			if lexists(sc.gone) {
				t.Errorf("%s still exists", sc.gone)
			}
			if len(e.reg.rows) != 0 {
				t.Errorf("registry row kept: %v", e.reg.rows)
			}
		})
	}
}

// What lies behind a link that leaves the media dirs must not show in the answer.
func TestRemoveOutsideLinkAnswersTheSameWhateverLiesBehindIt(t *testing.T) {
	e := newCharEnv(t)
	outside := t.TempDir()
	rmMkdir(t, e.movies, e.tv)
	rmLink(t, outside, filepath.Join(e.movies, "link"))
	rmLink(t, filepath.Join(outside, "gone"), filepath.Join(e.movies, "dangling"))
	rmStub(t, e, filepath.Join(outside, "exists.mkv"))
	if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	rmMkdir(t, filepath.Join(outside, "dir"))

	reqs := []string{
		"link/exists.mkv", "link/missing.mkv", "link/dir/a.mkv", "link/nosuchdir/a.mkv",
		"link/nosuchdir/deeper/a.mkv", "link/file.txt/a.mkv", "dangling/a.mkv", "dangling/sub/a.mkv",
	}
	var want *Error
	for _, rel := range reqs {
		req := filepath.Join(e.movies, rel)
		_, err := e.m.Remove(context.Background(), RemoveRequest{Path: req})
		apiErr, ok := err.(*Error)
		if !ok {
			t.Fatalf("%s: err = %v, want a library error", rel, err)
		}
		got := &Error{Status: apiErr.Status, Message: strings.ReplaceAll(apiErr.Message, req, "<path>")}
		if want == nil {
			want = got
		}
		if got.Status != http.StatusBadRequest || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: answered %d %q, want %d %q", rel, got.Status, got.Message, want.Status, want.Message)
		}
	}
	if !lexists(filepath.Join(outside, "exists.mkv")) || len(e.eng.removed) != 0 {
		t.Errorf("something was removed: %v", e.eng.removed)
	}
}

// A media dir that is missing, or a dangling link, only means "not found" for a
// relative request: it must not turn that into a refusal.
func TestRemoveRelativeWithAnUnusableTVDir(t *testing.T) {
	states := map[string]func(t *testing.T, e *charEnv){
		"tv dir missing": func(t *testing.T, e *charEnv) {},
		"tv dir a dangling symlink": func(t *testing.T, e *charEnv) {
			rmLink(t, filepath.Join(t.TempDir(), "gone"), e.tv)
		},
	}
	tests := []struct {
		name   string
		req    string
		exists bool
	}{
		{"missing movie by name", "nope.mkv", false},
		{"missing movie by fuse_path", "movies/nope.mkv", false},
		{"movie by name", "a.mkv", true},
		{"movie by fuse_path", "movies/a.mkv", true},
	}
	for state, prepare := range states {
		for _, tc := range tests {
			t.Run(state+", "+tc.name, func(t *testing.T) {
				e := newCharEnv(t)
				rmMkdir(t, e.movies)
				prepare(t, e)
				stub := filepath.Join(e.movies, "a.mkv")
				rmStub(t, e, stub)

				resp, err := e.m.Remove(context.Background(), RemoveRequest{Path: tc.req})

				if !tc.exists {
					if err == nil {
						t.Fatalf("removed %v, want 404", resp.Removed)
					}
					if got := statusOf(t, err); got != http.StatusNotFound {
						t.Fatalf("status = %d (%v), want 404", got, err)
					}
					if !lexists(stub) {
						t.Error("the unrelated stub was deleted")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(resp.Removed, []string{stub}) || lexists(stub) {
					t.Fatalf("removed = %v, stub exists = %v", resp.Removed, lexists(stub))
				}
			})
		}
	}
}
