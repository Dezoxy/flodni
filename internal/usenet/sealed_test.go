package usenet

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func syntheticWrappingKey(fill byte) []byte { return bytes.Repeat([]byte{fill}, 32) }

func syntheticSealedRecord(name string, keyBytes int) record {
	r := storedRecord()
	r.Name = name
	r.Spans[0].Length = 8
	r.Spans[1].Size, r.Spans[1].Stride, r.Spans[1].Length = 12, 12, 8
	r.crypt = &archiveKey{key: bytes.Repeat([]byte("d"), keyBytes)}
	copy(r.crypt.iv[:], []byte("synthetic-IV-123"))
	return r
}

func TestArchiveKeyConfiguration(t *testing.T) {
	for _, key := range [][]byte{{}, make([]byte, 32), syntheticWrappingKey(1)[:31], make([]byte, 48)} {
		if lib, err := OpenWithArchiveKey(t.TempDir(), articleFixture(), DefaultCatalogQuotaBytes, key); lib != nil || !errors.Is(err, ErrInvalidArchiveKey) {
			t.Fatal("invalid wrapping key was accepted")
		}
	}
	lib, err := OpenWithArchiveKey(t.TempDir(), articleFixture(), DefaultCatalogQuotaBytes, nil)
	if err != nil || lib.ArchiveKeyReady() {
		t.Fatal("a missing wrapping key enabled encrypted admission")
	}
}

func TestSealedManifestStableIdentityAndPrivateEncoding(t *testing.T) {
	for _, width := range []int{16, 32} {
		dir := t.TempDir()
		key := syntheticWrappingKey(11)
		recovery := bytes.Clone(key)
		lib, err := OpenWithArchiveKey(dir, articleFixture(), DefaultCatalogQuotaBytes, key)
		if err != nil || !lib.ArchiveKeyReady() {
			t.Fatal("synthetic wrapping key did not enable encryption")
		}
		clear(key) // Opening the catalog has already copied its key schedule.
		r := syntheticSealedRecord("encrypted.mkv", width)
		r.password = []byte("this-synthetic-password-must-not-be-serialized")
		id, data, err := lib.encodeManifest([]record{r})
		same, again, repeat := lib.encodeManifest([]record{r})
		records, _ := json.Marshal([]record{r})
		if err != nil || repeat != nil || id == "" || same != id || id == manifestID(records) ||
			bytes.Equal(data, again) || len(data) != len(again) || data[0] != '{' {
			t.Fatal("unstable encrypted identity or missing randomized authenticated envelope")
		}
		for _, secret := range [][]byte{r.password, r.crypt.key, r.crypt.iv[:], recovery} {
			for _, encoded := range []string{string(secret), hex.EncodeToString(secret), base64.StdEncoding.EncodeToString(secret)} {
				if bytes.Contains(data, []byte(encoded)) {
					t.Fatal("secret material appeared in the manifest")
				}
			}
		}
		var legacy []record
		if json.Unmarshal(data, &legacy) == nil {
			t.Fatal("a legacy array decoder accepted an encrypted envelope")
		}
		if err := lib.writeManifest(id+".json", data); err != nil {
			t.Fatal(err)
		}
		if err := lib.writeManifest(id+".json", again); !errors.Is(err, ErrManifestConflict) {
			t.Fatal("a duplicate encrypted identity replaced its manifest")
		}
		restored, err := OpenWithArchiveKey(dir, articleFixture(), DefaultCatalogQuotaBytes, recovery)
		if err != nil {
			t.Fatal(err)
		}
		release := restored.Get(id)
		if s := restored.Status(); release == nil || len(release.Files) != 1 || s.UsedBytes != int64(len(data)) ||
			s.Locked != 0 || !restored.ArchiveKeyReady() {
			t.Fatal("encrypted release identity or catalog accounting changed after restart")
		}
		f := release.Files[0]
		if f.Size != r.Size || !f.crypt.equal(r.crypt) {
			t.Fatal("restored catalog did not preserve the logical size and archive cipher")
		}
		api, err := json.Marshal(release)
		expect := `{"id":"` + id + `","files":[{"name":"encrypted.mkv","size":9}]}`
		if err != nil || string(api) != expect {
			t.Fatal("release API differs from the original metadata schema")
		}
	}
}

func TestLockedManifestsPreserveClearAndReadableReleases(t *testing.T) {
	dir := t.TempDir()
	firstKey, secondKey := syntheticWrappingKey(12), syntheticWrappingKey(13)
	firstLib, err := OpenWithArchiveKey(dir, articleFixture(), DefaultCatalogQuotaBytes, firstKey)
	if err != nil {
		t.Fatal(err)
	}
	secondLib, err := OpenWithArchiveKey(t.TempDir(), articleFixture(), DefaultCatalogQuotaBytes, secondKey)
	if err != nil {
		t.Fatal(err)
	}
	firstID, first, err := firstLib.encodeManifest([]record{syntheticSealedRecord("first.mkv", 16)})
	if err != nil {
		t.Fatal(err)
	}
	secondID, second, err := secondLib.encodeManifest([]record{syntheticSealedRecord("second.mkv", 32)})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal([]record{storedRecord()})
	if err != nil {
		t.Fatal(err)
	}
	plainID := manifestID(plain)
	var total int64
	for id, data := range map[string][]byte{firstID: first, secondID: second, plainID: plain} {
		if err := firstLib.writeManifest(id+".json", data); err != nil {
			t.Fatal(err)
		}
		total += int64(len(data))
	}
	for _, tc := range []struct {
		key      []byte
		locked   int64
		readable string
	}{
		{nil, 2, ""},
		{syntheticWrappingKey(14), 2, ""},
		{firstKey, 1, firstID},
		{secondKey, 1, secondID},
	} {
		lib, err := OpenWithArchiveKey(dir, articleFixture(), total, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		loaded := int64(1)
		if tc.readable != "" {
			loaded++
			if lib.Get(tc.readable) == nil {
				t.Fatal("a locked entry hid a decryptable entry")
			}
		}
		if s := lib.Status(); lib.ArchiveKeyReady() || s.Locked != tc.locked || s.Invalid != 0 ||
			s.Releases != loaded || s.UsedBytes != total || lib.Get(plainID) == nil {
			t.Fatal("locked release accounting affected clear media or admission readiness")
		}
		if _, _, err := lib.encodeManifest([]record{syntheticSealedRecord("new.mkv", 16)}); !errors.Is(err, ErrUnsupported) {
			t.Fatal("a catalog with locked entries admitted a newly encrypted manifest")
		}
		if _, err := lib.Add(t.Context(), []byte(videoNZB)); !errors.Is(err, ErrCatalogFull) {
			t.Fatal("locked entries were excluded from the quota")
		}
		saved, err := os.ReadFile(filepath.Join(dir, secondID+".json"))
		if err != nil || !bytes.Equal(saved, second) {
			t.Fatal("a locked entry was modified on disk")
		}
	}
	lib, err := OpenWithArchiveKey(dir, articleFixture(), total+4096, firstKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lib.Add(t.Context(), []byte(videoNZB)); err != nil {
		t.Fatal("locked encryption stopped a clear import")
	}
}

func TestSealedManifestRejectsMalformedAndUnauthenticEntries(t *testing.T) {
	key := syntheticWrappingKey(15)
	original, err := OpenWithArchiveKey(t.TempDir(), articleFixture(), DefaultCatalogQuotaBytes, key)
	if err != nil {
		t.Fatal(err)
	}
	id, good, err := original.encodeManifest([]record{syntheticSealedRecord("encrypted.mkv", 32)})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		transform func(sealedManifest) sealedManifest
		locked    bool
	}{
		{"wrong version", func(m sealedManifest) sealedManifest { m.Version++; return m }, false},
		{"duplicate member", func(m sealedManifest) sealedManifest { m.Records = append(m.Records, m.Records[0]); return m }, false},
		{"bad segment geometry", func(m sealedManifest) sealedManifest { m.Records[0].Spans[0].Stride = 0; return m }, false},
		{"bad offset", func(m sealedManifest) sealedManifest { m.Records[0].Spans[0].Offset = 0; return m }, false},
		{"packed length mismatch", func(m sealedManifest) sealedManifest { m.Records[0].Spans[0].Length--; return m }, false},
		{"overflow-safe packed length", func(m sealedManifest) sealedManifest { m.Records[0].Size = math.MaxInt64; return m }, false},
		{"duplicate article", func(m sealedManifest) sealedManifest {
			m.Records[0].Spans[1].IDs[0] = m.Records[0].Spans[0].IDs[0]
			return m
		}, false},
		{"truncated ciphertext", func(m sealedManifest) sealedManifest { m.Sealed = m.Sealed[1:]; return m }, false},
		{"modified ciphertext", func(m sealedManifest) sealedManifest { m.Sealed[0] ^= 0x80; return m }, true},
		{"modified metadata under new valid identity", func(m sealedManifest) sealedManifest { m.Records[0].Name = "altered.mkv"; return m }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m sealedManifest
			if err := json.Unmarshal(good, &m); err != nil {
				t.Fatal(err)
			}
			m = tc.transform(m)
			data, _ := json.Marshal(m)
			metadata, _ := json.Marshal(m.Records)
			digest := sealedManifestDigest(metadata)
			newID := hex.EncodeToString(digest[:])
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, newID+".json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			lib, err := OpenWithArchiveKey(dir, articleFixture(), DefaultCatalogQuotaBytes, key)
			if err != nil {
				t.Fatal(err)
			}
			s := lib.Status()
			if lib.Get(newID) != nil || s.UsedBytes != int64(len(data)) ||
				tc.locked && (s.Locked != 1 || s.Invalid != 0 || lib.ArchiveKeyReady()) ||
				!tc.locked && (s.Locked != 0 || s.Invalid != 1 || !lib.ArchiveKeyReady()) {
				t.Fatal("tampered catalog was published or misclassified")
			}
		})
	}
	for _, data := range [][]byte{
		append([]byte(`{"version":1,`), good[1:]...),
		append([]byte(`{"unknown":0,`), good[1:]...),
		bytes.Replace(good, []byte(`{"name":"encrypted.mkv"`), []byte(`{"name":"encrypted.mkv","name":"encrypted.mkv"`), 1),
		append(bytes.Clone(good), '\n'),
	} {
		if _, err := sealedRecords(data, id, original.archiveSeal); !errors.Is(err, ErrInvalidNZB) {
			t.Fatal("noncanonical or duplicate JSON fields were admitted")
		}
	}
}

func TestExactNZBPasswordIntake(t *testing.T) {
	raw := namedVolumesNZB("asset.part02.rar", "asset.part01.rar")
	if !bytes.Contains(raw, []byte("<nzb>")) {
		t.Fatal("unexpected synthetic source format")
	}
	for _, tc := range []struct {
		name, meta, want string
		invalid          bool
	}{
		{"exact text and whitespace", `<meta type="password"> abc&amp;d&#13; </meta>`, " abc&d\r ", false},
		{"exact unicode text", `<meta type="password"> a🧪á </meta>`, " a🧪á ", false},
		{"legacy case still checks clear only", `<meta type="PASSWORD">a</meta>`, "", false},
		{"attributes do not supply a password", `<meta type="password" value="a">b</meta>`, "", false},
		{"foreign meta does not supply a password", `<x:meta xmlns:x="urn:synthetic" type="password">a</x:meta>`, "", false},
		{"comment does not supply a joined password", `<meta type="password">a<!-- break -->b</meta>`, "", false},
		{"empty does not supply a password", `<meta type="password"/>`, "", false},
		{"overbound does not supply a truncated password", `<meta type="password">` + strings.Repeat("x", maxRARPasswordBytes+1) + `</meta>`, "", false},
		{"too many characters cannot supply a password", `<meta type="password">` + strings.Repeat("x", maxRARPasswordChars+1) + `</meta>`, "", false},
		{"two tags rejected", `<meta type="password">a</meta><meta type="password">b</meta>`, "", true},
		{"nested XML rejected", `<meta type="password">a<x>b</x></meta>`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := bytes.Replace(raw, []byte("<nzb>"), []byte("<nzb><head>"+tc.meta+"</head>"), 1)
			results, err := parseNZBWithPassword(body, true)
			if tc.invalid {
				if err == nil {
					t.Fatal("malformed password tag was accepted")
				}
				return
			}
			if err != nil || len(results) != 2 || !results[0].verifyPlain ||
				results[0].Name != "asset.part01.rar" || string(results[0].password) != tc.want ||
				len(results[1].password) != 0 {
				t.Fatal("incorrect selection or handling of tagged password text")
			}
			clear(results[0].password)
			disabled, err := parseNZB(body)
			if err != nil || len(disabled[0].password) != 0 || !disabled[0].verifyPlain {
				t.Fatal("disabled parser retained password or dropped clear video proof")
			}
		})
	}
	body := bytes.Replace(namedVolumesNZB("asset.mkv"), []byte("<nzb>"), []byte(`<nzb><head><meta type="password">a</meta></head>`), 1)
	results, err := parseNZBWithPassword(body, true)
	if err != nil || len(results) != 1 || !results[0].verifyPlain || len(results[0].password) != 0 {
		t.Fatal("a direct-media tag was retained as executable password material")
	}
}

func TestNZBPasswordIntakeNamespace(t *testing.T) {
	raw := namedVolumesNZB("asset.part02.rar", "asset.part01.rar")
	for _, tc := range []struct{ name, root, want string }{
		{"unqualified", "<nzb>", "synthetic"},
		{"standard", `<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">`, "synthetic"},
		{"foreign", `<nzb xmlns="urn:synthetic">`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := bytes.Replace(raw, []byte("<nzb>"), []byte(tc.root+`<head><meta type="password">synthetic</meta></head>`), 1)
			records, err := parseNZBWithPassword(body, true)
			if err != nil || len(records) != 2 || !records[0].verifyPlain || string(records[0].password) != tc.want {
				t.Fatal("NZB namespace did not preserve clear proof and limit password intake")
			}
			clear(records[0].password)
		})
	}
}
