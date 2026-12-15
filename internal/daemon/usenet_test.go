package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flodni/internal/apiauth"
	"flodni/internal/usenet"
)

func TestUsenetStartup(t *testing.T) {
	source, state := t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "provider.json")
	const valid = `{"address":"localhost:563","username":"fixture","password":"fixture"}`
	set := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	auth, err := apiauth.Load(apiauth.LoadOptions{APIToken: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	lib, stop, err := startUsenet("", source, state, nil)
	if err != nil || lib != nil {
		t.Fatalf("disabled: lib=%v err=%v", lib, err)
	}
	stop()
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("disabled changed state: %v, %v", entries, err)
	}
	refuse := func(tokens *apiauth.Tokens) {
		t.Helper()
		_, closeFn, err := startUsenet(path, source, state, tokens)
		if err == nil {
			closeFn()
			t.Fatal("expected startup refusal")
		}
		if strings.Contains(err.Error(), "fixture") {
			t.Fatal("startup error leaked config")
		}
	}
	refuse(auth) // missing file
	for _, content := range []string{"{", valid + valid, `{"fixture":true}`, "{}", strings.Repeat(" ", 16<<10) + valid} {
		set(content)
		refuse(auth)
	}
	set(valid)
	if _, _, err := startUsenet(path, filepath.Dir(path), state, auth); err == nil {
		t.Fatal("provider file under the mount source was accepted")
	}
	refuse(nil) // open control port
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	refuse(auth)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	linkedState := t.TempDir()
	if err := os.Symlink(source, filepath.Join(linkedState, "usenet")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(source, filepath.Join(linkedState, "root")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(source, "STATE"),              // not yet created
		linkedState,                                 // final directory redirects to source
		filepath.Join(linkedState, "root", "STATE"), // ancestor redirects to source
	} {
		if _, _, err := startUsenet(path, source, dir, auth); err == nil {
			t.Fatalf("unsafe state directory accepted: %s", dir)
		}
	}
	if entries, err := os.ReadDir(source); err != nil || len(entries) != 0 {
		t.Fatalf("startup wrote into the source directory: %v, %v", entries, err)
	}
	state = filepath.Join(state, "STATE") // normal first run
	lib, stop, err = startUsenet(path, source, state, auth)
	if err != nil || lib == nil {
		t.Fatalf("enabled: lib=%v err=%v", lib, err)
	}
	stop()
	if _, err := os.Stat(filepath.Join(state, "usenet")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", filepath.Join(source, "usenet")); err != nil {
		t.Fatal(err)
	}
	refuse(auth)
}

type nzbFetch func(context.Context, string) (usenet.Article, error)

func (f nzbFetch) Fetch(ctx context.Context, id string) (usenet.Article, error) {
	return f(ctx, id)
}

func TestUsenetUpload(t *testing.T) {
	const nzb = `<nzb><file subject="test.mkv"><segments><segment bytes="10" number="1">one@example.org</segment></segments></file></nzb>`
	call := func(h http.HandlerFunc, method, content string, code int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/api/library/nzb", strings.NewReader(content))
		rec := httptest.NewRecorder()
		h(rec, req)
		if rec.Code != code || strings.Contains(rec.Body.String(), "one@example.org") {
			t.Fatalf("want %d and no message IDs, got %d %q", code, rec.Code, rec.Body.String())
		}
		return rec
	}
	call(newNZBHandler(nil), "POST", nzb, 404)
	var handler http.HandlerFunc
	var failure error
	lib, err := usenet.Open(t.TempDir(), nzbFetch(func(ctx context.Context, id string) (usenet.Article, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("unbounded fetch")
		}
		if failure != nil {
			return usenet.Article{}, failure
		}
		call(handler, "POST", nzb, 429)
		return usenet.Article{Data: []byte("\x1a\x45\xdf\xa3data"), Size: 8, Part: 1}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	handler = newNZBHandler(lib)
	call(handler, "GET", nzb, 405)
	call(handler, "POST", "https://example.org", 400)
	call(handler, "POST", strings.Repeat("x", usenet.MaxNZBBytes+1), 413)
	call(handler, "POST", strings.Replace(nzb, ".mkv", ".rar", 1), 422)
	failure = errors.New("provider detail one@example.org")
	call(handler, "POST", nzb, 502)
	failure = context.DeadlineExceeded
	call(handler, "POST", nzb, 504)
	failure = usenet.ErrCatalogFull
	call(handler, "POST", nzb, 507)
	failure = nil
	rec := call(handler, "POST", nzb, 201)
	var result struct {
		ID    string
		Files []struct {
			Path string
			Size int64
		}
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if lib.Get(result.ID) == nil || len(result.Files) != 1 || result.Files[0].Path != "usenet/"+result.ID+"/test.mkv" || result.Files[0].Size != 8 {
		t.Fatalf("bad response: %s", rec.Body.String())
	}
}
