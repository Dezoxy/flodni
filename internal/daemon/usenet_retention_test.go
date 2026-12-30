package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flodni/internal/apiauth"

	"golang.org/x/sys/unix"
)

func TestUsenetCatalogCLI(t *testing.T) {
	t.Setenv(usenetArchiveKeyEnv, "")
	var out, diagnostic bytes.Buffer
	args := []string{"--catalog", filepath.Join(t.TempDir(), "private-value"), "--library", t.TempDir(), "--staging", t.TempDir(), "--bridge", t.TempDir(), "--target-prefix", "/virtual/usenet", "--quota-bytes", "1024"}
	for _, tc := range []struct {
		extra []string
		want  int
	}{
		{nil, 1},
		{[]string{"--mode", "rebind"}, 2},
		{[]string{"--mode", "rebind", "--backup-verified"}, 1},
		{[]string{"--mode", "rebind", "--backup-verified", "--restore-id", strings.Repeat("a", 64)}, 2}, {[]string{"--mode", "apply"}, 2}, {[]string{"--restore-id", "private-value"}, 2}, {[]string{"--grace-days", "0"}, 2},
		{[]string{"--grace-days", "1"}, 2}, {[]string{"--grace-days", "13"}, 2},
		{[]string{"--grace-days", "14"}, 1}, {[]string{"--grace-days", "36500"}, 1}, {[]string{"--grace-days", "36501"}, 2}, {[]string{"--private-value"}, 2}, {[]string{"--help"}, 0},
	} {
		out.Reset()
		diagnostic.Reset()
		got := usenetCatalogMain(context.Background(), append(args, tc.extra...), &out, &diagnostic)
		if got != tc.want || strings.Contains(out.String()+diagnostic.String(), "private-value") {
			t.Fatalf("code %d, out %q, err %q", got, out.String(), diagnostic.String())
		}
		if got == 0 && !strings.Contains(out.String(), "rebind") {
			t.Fatal("missing rebind help")
		}
		if got == 1 && !json.Valid(out.Bytes()) {
			t.Fatal(out.String())
		}
	}
}

func TestUsenetCatalogDaemonLocksUntilShutdown(t *testing.T) {
	t.Setenv(usenetArchiveKeyEnv, "")
	source, state := t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(`{"address":"localhost:563","username":"fixture","password":"fixture"}`), 0600); err != nil {
		t.Fatal(err)
	}
	auth, err := apiauth.Load(apiauth.LoadOptions{APIToken: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	u, stop, err := startUsenet(path, source, state, auth)
	if err != nil || u.library == nil {
		t.Fatalf("startup %v %v", u, err)
	}
	defer stop()
	d, err := os.Open(filepath.Join(state, "usenet"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	lock := func() error { return unix.Flock(int(d.Fd()), unix.LOCK_EX|unix.LOCK_NB) }
	if lock() == nil {
		t.Fatal("exclusive lock during startup")
	}
	stop()
	if err := lock(); err != nil {
		t.Fatal(err)
	}
	u, closeFn, err := startUsenet(path, source, state, auth)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if u.library != nil || u.reason != "catalog_unavailable" {
		t.Fatal("startup ignored exclusive catalog lock")
	}
}

func TestUsenetCatalogCLISealed(t *testing.T) {
	catalog, library, staging, bridge := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for _, d := range []string{catalog, bridge} {
		if err := os.Chmod(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeUsenetKeyFixture(t, filepath.Join(bridge, "usenet.json"), "{}", 0600)
	key := bytes.Repeat([]byte{0xa5}, 32)
	keyFile := filepath.Join(t.TempDir(), "private-key")
	writeUsenetKeyFixture(t, keyFile, strings.Repeat("a5", 32), 0400)
	id := writeUsenetSealedFixture(t, catalog, key)
	if err := os.Symlink("/virtual/usenet/"+id+"/locked.mkv", filepath.Join(library, "hidden")); err != nil {
		t.Fatal(err)
	}
	args := []string{"--catalog", catalog, "--library", library, "--staging", staging, "--bridge", bridge, "--target-prefix", "/virtual/usenet", "--quota-bytes", "1024"}
	for _, path := range []string{"", keyFile + ".missing", keyFile} {
		t.Setenv(usenetArchiveKeyEnv, path)
		var out, diagnostic bytes.Buffer
		code := usenetCatalogMain(t.Context(), args, &out, &diagnostic)
		if (code == 0) != (path == keyFile) || !json.Valid(out.Bytes()) {
			t.Fatalf("sealed catalog pass %d: %s", code, out.Bytes())
		}
		for _, secret := range []string{id, "private-key", catalog, "locked.mkv", strings.Repeat("a5", 32)} {
			if strings.Contains(out.String()+diagnostic.String(), secret) {
				t.Fatal("catalog command disclosed a private value")
			}
		}
		if code == 0 && (!strings.Contains(out.String(), `"grace_days":14`) || !strings.Contains(out.String(), `"mode":"preview"`)) {
			t.Fatal("unexpected defaults")
		}
	}
}
