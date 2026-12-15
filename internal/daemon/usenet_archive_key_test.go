package daemon

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flodni/internal/apiauth"
	"flodni/internal/usenet"
)

func writeUsenetKeyFixture(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func TestUsenetArchiveKeyFileValidation(t *testing.T) {
	source, secrets := t.TempDir(), t.TempDir()
	value := strings.Repeat("a5", 32)
	for _, tc := range []struct {
		name, data string
		mode       os.FileMode
		valid      bool
	}{
		{"hex", value, 0o400, true},
		{"lf", strings.ToUpper(value) + "\n", 0o400, true},
		{"zero", strings.Repeat("0", 64), 0o400, false},
		{"bad hex", value[:63] + "z", 0o400, false},
		{"empty", "", 0o400, false},
		{"leading space", " " + value, 0o400, false},
		{"extra line", value + "\n\n", 0o400, false},
		{"crlf", value + "\r\n", 0o400, false},
		{"broad mode", value, 0o440, false},
		{"writable mode", value, 0o600, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(secrets, tc.name)
			writeUsenetKeyFixture(t, path, tc.data, tc.mode)
			key, err := loadUsenetArchiveKey(source, path)
			defer clear(key)
			if tc.valid {
				if err != nil || hex.EncodeToString(key) != value {
					t.Fatalf("valid synthetic key could not be loaded: %v", err)
				}
			} else if err == nil || key != nil || strings.Contains(err.Error(), path) || strings.Contains(err.Error(), value) {
				t.Fatal("invalid key was accepted or its path or data leaked")
			}
		})
	}
	inside := filepath.Join(source, "inside")
	writeUsenetKeyFixture(t, inside, value, 0o400)
	link := filepath.Join(secrets, "symlink")
	if err := os.Symlink(filepath.Join(secrets, "hex"), link); err != nil {
		t.Fatal(err)
	}
	parentLink := filepath.Join(t.TempDir(), "parent-link")
	if err := os.Symlink(secrets, parentLink); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{inside, link, filepath.Join(parentLink, "hex"), secrets, filepath.Join(secrets, "missing"), "relative"} {
		if key, err := loadUsenetArchiveKey(source, path); key != nil || err == nil {
			t.Fatal("unsafe or unavailable key path accepted")
		}
	}
}

// Write one synthetic sealed record using the persistent catalog format. The
// record needs no NNTP data for startup to validate and publish its metadata.
func writeUsenetSealedFixture(t *testing.T, dir string, key []byte) string {
	t.Helper()
	const records = `[{"name":"locked.mkv","size":17,"spans":[{"size":24,"stride":24,"ids":["vol1@test"],"offset":4,"length":16},{"size":24,"stride":24,"ids":["vol2@test"],"offset":4,"length":16}]}]`
	digest := sha256.Sum256([]byte("flodni/usenet/sealed-manifest/v1\x00" + records))
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	seal, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte{0x42}, 32) // synthetic member IV and AES-128 key
	envelope, err := json.Marshal(struct {
		Version int             `json:"version"`
		Records json.RawMessage `json:"records"`
		Sealed  []byte          `json:"sealed"`
	}{1, json.RawMessage(records), seal.Seal(nil, nil, payload, digest[:])})
	if err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(digest[:])
	if err := os.WriteFile(filepath.Join(dir, id+".json"), envelope, 0o600); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestUsenetArchiveKeyStartupAndReload(t *testing.T) {
	source, state, secrets := t.TempDir(), t.TempDir(), t.TempDir()
	providerPath := filepath.Join(secrets, "provider.json")
	writeUsenetKeyFixture(t, providerPath, `{"address":"127.0.0.1:1","username":"fixture","password":"fixture"}`, 0o600)
	tokens, err := apiauth.Load(apiauth.LoadOptions{APIToken: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	clearSource := nzbFetch(func(context.Context, string) (usenet.Article, error) {
		return usenet.Article{Part: 1, Size: 8, Data: []byte("\x1a\x45\xdf\xa3data")}, nil
	})
	catalogDir := filepath.Join(state, "usenet")
	initial, err := usenet.Open(catalogDir, clearSource)
	if err != nil {
		t.Fatal(err)
	}
	clearRelease, err := initial.Add(t.Context(), []byte(`<nzb><file subject="clear.mkv"><segments><segment number="1">clear@test</segment></segments></file></nzb>`))
	if err != nil {
		t.Fatal(err)
	}
	good := bytes.Repeat([]byte{0xa5}, 32)
	goodPath := filepath.Join(secrets, "good")
	writeUsenetKeyFixture(t, goodPath, hex.EncodeToString(good), 0o400)
	wrongPath := filepath.Join(secrets, "wrong")
	writeUsenetKeyFixture(t, wrongPath, strings.Repeat("b6", 32), 0o400)
	stateKeyPath := filepath.Join(catalogDir, "key")
	writeUsenetKeyFixture(t, stateKeyPath, hex.EncodeToString(good), 0o400)

	start := func(t *testing.T, keyPath string) *usenetRuntime {
		t.Helper()
		t.Setenv(usenetArchiveKeyEnv, keyPath)
		u, stop, err := startUsenet(providerPath, source, state, tokens)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(stop)
		if !u.status().Ready || u.library.Get(clearRelease.ID) == nil {
			t.Fatal("Usenet did not keep the clear release available")
		}
		return u
	}
	if status := start(t, "").status(); status.ArchiveKeyReady || status.Degraded {
		t.Fatalf("unconfigured legacy startup status: %+v", status)
	}
	lockedID := writeUsenetSealedFixture(t, catalogDir, good)
	for _, tc := range []struct {
		name, path, reason string
		keyReady           bool
		locked             int64
	}{
		{"configured", goodPath, "", true, 0},
		{"missing", filepath.Join(secrets, "missing"), "archive_key_unavailable", false, 1},
		{"in catalog", stateKeyPath, "archive_key_unavailable", false, 1},
		{"unconfigured", "", "archive_catalog_locked", false, 1},
		{"wrong", wrongPath, "archive_catalog_locked", false, 1},
		{"restored", goodPath, "", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := start(t, tc.path)
			if (u.library.Get(lockedID) != nil) != tc.keyReady {
				t.Fatal("wrong visibility for the encrypted release")
			}
			rec := httptest.NewRecorder()
			u.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/api/library/nzb/status", nil))
			var got usenetStatus
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &got) != nil || !got.Ready ||
				got.Reason != tc.reason || got.Degraded != (tc.reason != "") ||
				got.ArchiveKeyReady != tc.keyReady || got.Catalog.Locked != tc.locked || got.Catalog.Invalid != 0 ||
				!strings.Contains(rec.Body.String(), fmt.Sprintf(`"archive_key_ready":%t`, tc.keyReady)) {
				t.Fatalf("unexpected startup state: %+v", got)
			}
			for _, secret := range []string{goodPath, wrongPath, stateKeyPath, hex.EncodeToString(good), strings.Repeat("b6", 32)} {
				if strings.Contains(rec.Body.String(), secret) || strings.Contains(u.detail, secret) {
					t.Fatal("status disclosed a key path or value")
				}
			}
		})
	}
}

func TestUsenetArchiveKeyInSourceRefusesStartup(t *testing.T) {
	source, state := t.TempDir(), t.TempDir()
	value := strings.Repeat("a5", 32)
	writeUsenetKeyFixture(t, filepath.Join(source, "key"), value, 0o400)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(source, alias); err != nil {
		t.Fatal(err)
	}
	paths := []string{}
	for _, base := range []string{source, alias} {
		for _, name := range []string{"key", "missing"} {
			paths = append(paths, filepath.Join(base, name))
		}
	}
	dangling := filepath.Join(t.TempDir(), "missing-key-alias")
	if err := os.Symlink(filepath.Join(alias, "missing"), dangling); err != nil {
		t.Fatal(err)
	}
	for _, path := range append(paths, dangling) {
		t.Setenv(usenetArchiveKeyEnv, path)
		for _, provider := range []string{"", filepath.Join(t.TempDir(), "missing-config")} {
			_, stop, err := startUsenet(provider, source, state, nil)
			if stop != nil {
				stop()
			}
			if err == nil || !strings.Contains(err.Error(), "outside the source directory") ||
				strings.Contains(err.Error(), value) || strings.Contains(err.Error(), path) {
				t.Fatal("startup did not refuse an archive key path in the source")
			}
		}
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatal("startup modified state before rejecting the archive key path")
	}
}
