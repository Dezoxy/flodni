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

func syntheticSealedRecords(name string, keyBytes int) ([]record, *archiveKey) {
	r := storedRecord()
	r.Name = name
	r.Spans[0].Length = 8
	r.Spans[1].Size, r.Spans[1].Stride, r.Spans[1].Length = 12, 12, 8
	key := &archiveKey{key: bytes.Repeat([]byte("d"), keyBytes)}
	copy(key.iv[:], []byte("synthetic-IV-123"))
	return []record{r}, key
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
		records, member := syntheticSealedRecords("encrypted.mkv", width)
		id, data, err := lib.encodeManifest(records, member)
		other := &archiveKey{key: bytes.Repeat([]byte("w"), width), iv: [16]byte{0xbd}}
		same, again, repeat := lib.encodeManifest(records, other)
		metadata, _ := json.Marshal(records)
		const previousID = "eb355e088bed4a28ca243bd2df2c05cc0df7eefb5c8f15deb3162ed94c65abfb"
		if err != nil || repeat != nil || id != previousID || same != id || id == manifestID(metadata) ||
			bytes.Equal(data, again) || len(data) != len(again) || data[0] != '{' {
			t.Fatal("unstable encrypted identity or missing randomized authenticated envelope")
		}
		for _, secret := range [][]byte{member.key, member.iv[:], other.key, recovery} {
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
		detail, err := restored.resolveFile(t.Context(), f, false)
		if err != nil || f.Size != records[0].Size || f.crypt != nil || !detail.crypt.equal(member) {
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
	firstID, first, err := firstLib.encodeManifest(syntheticSealedRecords("first.mkv", 16))
	if err != nil {
		t.Fatal(err)
	}
	secondID, second, err := secondLib.encodeManifest(syntheticSealedRecords("second.mkv", 32))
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
		if _, _, err := lib.encodeManifest(syntheticSealedRecords("new.mkv", 16)); !errors.Is(err, ErrUnsupported) {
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
	id, good, err := original.encodeManifest(syntheticSealedRecords("encrypted.mkv", 32))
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
		if _, _, err := sealedRecords(data, id, original.archiveSeal); !errors.Is(err, ErrInvalidNZB) {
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
			var admission nzbAdmission
			results, err := admission.parse(body, true)
			if tc.invalid {
				if err == nil {
					t.Fatal("malformed password tag was accepted")
				}
				return
			}
			if err != nil || len(results) != 2 || !admission.verifyPlain ||
				results[0].Name != "asset.part01.rar" || string(admission.password) != tc.want {
				t.Fatal("incorrect selection or handling of tagged password text")
			}
			admission.reset()
			var disabled nzbAdmission
			_, err = disabled.parse(body, false)
			if err != nil || len(disabled.password) != 0 || !disabled.verifyPlain {
				t.Fatal("disabled parser retained password or dropped clear video proof")
			}
		})
	}
	body := bytes.Replace(namedVolumesNZB("asset.mkv"), []byte("<nzb>"), []byte(`<nzb><head><meta type="password">a</meta></head>`), 1)
	var admission nzbAdmission
	results, err := admission.parse(body, true)
	if err != nil || len(results) != 1 || !admission.verifyPlain || len(admission.password) != 0 {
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
			var admission nzbAdmission
			records, err := admission.parse(body, true)
			if err != nil || len(records) != 2 || !admission.verifyPlain || string(admission.password) != tc.want {
				t.Fatal("NZB namespace did not preserve clear proof and limit password intake")
			}
			admission.reset()
		})
	}
}

func TestNZBAdmissionReuseClearsPassword(t *testing.T) {
	taggedArchive := []byte(passwordTagged(string(namedVolumesNZB("asset.part02.rar", "asset.part01.rar"))))
	disorderedArchive := []byte(passwordTagged(string(namedVolumesNZB("asset.part01.rar", "asset.part03.rar"))))
	clearVideo := namedVolumesNZB("asset.mkv")
	for _, tc := range []struct {
		name      string
		input     []byte
		allow     bool
		wantProof bool
		wantErr   error
	}{
		{"malformed XML", bytes.TrimSuffix(taggedArchive, []byte("</nzb>")), true, false, ErrInvalidNZB},
		{"invalid volume order", disorderedArchive, true, false, ErrUnsupported},
		{"untagged direct video", clearVideo, true, false, nil},
		{"tagged direct video", []byte(passwordTagged(string(clearVideo))), true, true, nil},
		{"archive key disabled", taggedArchive, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var admission nzbAdmission
			if _, err := admission.parse(taggedArchive, true); err != nil ||
				len(admission.password) == 0 || !admission.verifyPlain {
				t.Fatal("failed to populate synthetic admission context")
			}
			previous := admission.password
			_, err := admission.parse(tc.input, tc.allow)
			if !errors.Is(err, tc.wantErr) || len(admission.password) != 0 ||
				admission.verifyPlain != tc.wantProof || len(bytes.Trim(previous, "\x00")) != 0 {
				t.Fatal("reused admission held its previous password or proof state")
			}
		})
	}
}

func TestClearManifestIdentityIgnoresNZBPassword(t *testing.T) {
	for _, kind := range []string{"direct", "archive"} {
		t.Run(kind, func(t *testing.T) {
			var source *stubSource
			var raw string
			if kind == "direct" {
				source, raw = directTaggedFixture(".mkv")
			} else {
				video := taggedArchiveVideo(".mkv")
				var nzb []byte
				source, nzb = fixtureVolumeNZBWithStride(taggedArchiveVolumes(4, ".mkv", video), taggedArchiveStride)
				raw = string(nzb)
			}
			var wantID string
			var wantEncoded []byte
			for _, value := range []string{"", "synthetic-alpha-secret", "synthetic-beta-secret"} {
				input := raw
				if value != "" {
					input = strings.Replace(passwordTagged(raw), ignoredPassword, value, 1)
				}
				dir := t.TempDir()
				lib, err := OpenWithArchiveKey(dir, source, DefaultCatalogQuotaBytes, syntheticWrappingKey(17))
				if err != nil {
					t.Fatal(err)
				}
				rel, err := lib.Add(t.Context(), []byte(input))
				if err != nil {
					t.Fatal(err)
				}
				encoded, err := os.ReadFile(filepath.Join(dir, rel.ID+".json"))
				if err != nil {
					t.Fatal(err)
				}
				if value == "" {
					wantID, wantEncoded = rel.ID, encoded
				} else if rel.ID != wantID || !bytes.Equal(encoded, wantEncoded) ||
					bytes.Contains(encoded, []byte(value)) {
					t.Fatal("changing the NZB password changed a clear manifest or its release identity")
				}
				if len(encoded) == 0 || encoded[0] != '[' || rel.ID != manifestID(encoded) {
					t.Fatal("clear manifest did not preserve the legacy identity format")
				}
			}
		})
	}
}

func TestCatalogRejectsDifferentSealedEnvelopeWithSameReleaseID(t *testing.T) {
	dir := t.TempDir()
	key := syntheticWrappingKey(7)
	source := articleFixture()
	seed, err := OpenWithArchiveKey(dir, source, DefaultCatalogQuotaBytes, key)
	if err != nil {
		t.Fatal(err)
	}
	records, member := syntheticSealedRecords("fixture.mkv", 16)
	id, data, err := seed.encodeManifest(records, member)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.writeManifest(id+".json", data); err != nil {
		t.Fatal(err)
	}
	lib, err := OpenWithArchiveKey(dir, source, DefaultCatalogQuotaBytes, key)
	if err != nil {
		t.Fatal(err)
	}
	r := lib.Get(id)
	member.key[0]++
	other, data, err := seed.encodeManifest(records, member)
	if err != nil || other != id {
		t.Fatal("fixture changed release ID")
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := lib.Recheck(t.Context(), id); err == nil {
		t.Error("rechecked a substituted envelope")
	}
	if err := lib.RecheckScheduled(t.Context(), id); !errors.Is(err, os.ErrNotExist) {
		t.Error("scheduled recheck accepted a substituted envelope")
	}
	if _, err := lib.ReadAt(t.Context(), r.Files[0], make([]byte, 1), 0); err == nil || len(source.calls)+len(source.checks) != 0 {
		t.Error("substituted envelope reached the provider")
	}
}
