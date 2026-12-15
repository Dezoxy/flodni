package usenet

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"slices"
	"sync"
	"testing"
)

// These synthetic vectors were calculated independently with Python hashlib.
const rarTestPassword = "séek🎞"

type rarTestEncryption struct {
	archiveKey
	salt, check []byte
}

func rarTestParams(t *testing.T, version int) (member, header rarTestEncryption) {
	t.Helper()
	decode := func(s string) []byte {
		out, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if version == 4 {
		member.salt = []byte("saltR4!!")
		member.key = decode("5b9c3f9e00dfb62ae1f1ca3eb7d682bd")
		member.iv = [16]byte(decode("1e44b726ff11bbb9d942091e0f42f02a"))
		header.salt = []byte("headR4!!")
		header.key = decode("536115d3082ea415793411ff0618364e")
		header.iv = [16]byte(decode("97a533ee3486b4462f2bf67a5c7535d5"))
		return member, header
	}
	member.salt = []byte("saltForRarFormat")
	member.key = decode("460664cbdcb4209171271b120c129bfb957c3e19db45e176802553183d4a4118")
	member.iv = [16]byte{0xab, 0x34, 0x91, 0xef, 0x24, 0x16, 0xfb, 0xcd}
	member.check = decode("804bbf613a53e8490928e1b3")
	header.salt = []byte("headForRarFormat")
	header.key = decode("d1030ca1dc5b94b932c38d161d5a8a6a8fd78b3b8fc43a60c7201ab1275016a2")
	header.check = decode("170ad454647f4ec2d6414aaa")
	return member, header
}

func sealRARTestBytes(t *testing.T, key archiveKey, plain []byte) []byte {
	t.Helper()
	c, err := aes.NewCipher(key.key)
	if err != nil {
		t.Fatal(err)
	}
	size := (len(plain) + aes.BlockSize - 1) &^ (aes.BlockSize - 1)
	data := make([]byte, size)
	copy(data, plain)
	cipher.NewCBCEncrypter(c, key.iv[:]).CryptBlocks(data, data)
	return data
}

func rar4EncryptedTestVolumes(t *testing.T, plain []byte, encryptHeaders bool) ([][]byte, archiveKey) {
	t.Helper()
	member, header := rarTestParams(t, 4)
	whole := sealRARTestBytes(t, member.archiveKey, plain)
	volumes := rar4FixtureVolumes("fixture.mkv", whole, 701, 1655)
	le := binary.LittleEndian
	for i, v := range volumes {
		const fileStart = 20
		fileSize := int(le.Uint16(v[fileStart+5:]))
		main := bytes.Clone(v[7:fileStart])
		file := slices.Concat(v[fileStart:fileStart+fileSize], member.salt)
		le.PutUint16(file[3:], le.Uint16(file[3:])|0x404)
		le.PutUint16(file[5:], uint16(len(file)))
		le.PutUint32(file[11:], uint32(len(plain)))
		le.PutUint16(file, uint16(crc32.ChecksumIEEE(file[2:])))
		data := v[fileStart+fileSize : len(v)-9]
		end := v[len(v)-9:]
		if encryptHeaders {
			main[3] |= 0x80
			le.PutUint16(main, uint16(crc32.ChecksumIEEE(main[2:])))
			file = slices.Concat(header.salt, sealRARTestBytes(t, header.archiveKey, file))
			end = slices.Concat(header.salt, sealRARTestBytes(t, header.archiveKey, end))
		}
		volumes[i] = slices.Concat(v[:7], main, file, data, end)
	}
	return volumes, member.archiveKey
}

func rar5EncryptedTestVolumes(t *testing.T, plain []byte, encryptHeaders bool) ([][]byte, archiveKey) {
	t.Helper()
	const name = "fixture.mkv"
	member, header := rarTestParams(t, 5)
	whole := sealRARTestBytes(t, member.archiveKey, plain)
	cuts := []int{0, 701, 1655, len(whole)}
	var volumes [][]byte
	for i := range len(cuts) - 1 {
		main, file, end := []byte{1, 0, 1}, []byte{2, 3}, []byte{5, 0, 0}
		if i > 0 {
			main = []byte{1, 0, 3, byte(i)}
			file[1] |= 8
		}
		if i+1 < len(cuts)-1 {
			file[1] |= 16
			end[2] = 1
		}
		data := whole[cuts[i]:cuts[i+1]]
		extra := slices.Concat([]byte{1, 0, 1, 10}, member.salt, member.iv[:], member.check)
		if i+1 == len(cuts)-1 {
			extra[2] = 3 // keyed member CRC flag
		}
		file = append(file, byte(len(extra)+1))
		file = binary.AppendUvarint(file, uint64(len(data)))
		file = append(file, 0)
		file = binary.AppendUvarint(file, uint64(len(plain)))
		file = append(file, 0, 0, 0, byte(len(name)))
		file = append(file, name...)
		file = append(file, byte(len(extra)))
		file = append(file, extra...)

		start := []byte("Rar!\x1a\x07\x01\x00")
		main, file, end = rar5TestBlock(main...), rar5TestBlock(file...), rar5TestBlock(end...)
		if encryptHeaders {
			start = append(start, rar5TestBlock(slices.Concat([]byte{4, 0, 0, 1, 10}, header.salt, header.check)...)...)
			wrap := func(index byte, block []byte) []byte {
				key := header.archiveKey
				key.iv[0], key.iv[1] = byte(i), index
				return slices.Concat(key.iv[:], sealRARTestBytes(t, key, block))
			}
			main, file, end = wrap(1, main), wrap(2, file), wrap(3, end)
		}
		volumes = append(volumes, slices.Concat(start, main, file, data, end))
	}
	return volumes, member.archiveKey
}

func rarTestEndpoints(volume []byte) (Article, Article) {
	size := int64(len(volume))
	first := Article{Data: volume[:min(256, len(volume))], Size: size}
	last := Article{Data: volume[len(volume)-96:], Size: size, Begin: size - 96}
	return first, last
}

func TestRAREncryptedSplitMembers(t *testing.T) {
	plain, _ := fixtureVolumes()
	for _, version := range []int{4, 5} {
		for _, headers := range []bool{false, true} {
			t.Run(fmt.Sprintf("RAR%d/headers=%t", version, headers), func(t *testing.T) {
				build := rar4EncryptedTestVolumes
				if version == 5 {
					build = rar5EncryptedTestVolumes
				}
				volumes, wantKey := build(t, plain, headers)
				d := newRARDecoder([]byte(rarTestPassword))
				t.Cleanup(d.discardPassword)
				members := make([]rarMember, len(volumes))
				var workers sync.WaitGroup
				for i, volume := range volumes {
					workers.Go(func() {
						head, tail := rarTestEndpoints(volume)
						got, err := d.parse(t.Context(), head, tail, i, len(volumes))
						if err != nil || !got.crypt.equal(&wantKey) || got.name != "fixture.mkv" ||
							got.version != version || got.size != int64(len(plain)) {
							t.Errorf("volume %d did not expose the expected encrypted member: %v", i, err)
							return
						}
						members[i] = got
					})
				}
				workers.Wait()
				if t.Failed() {
					return
				}
				var whole []byte
				for i, m := range members {
					whole = append(whole, volumes[i][m.offset:m.offset+m.length]...)
				}
				c, err := aes.NewCipher(wantKey.key)
				if err != nil {
					t.Fatal(err)
				}
				cipher.NewCBCDecrypter(c, wantKey.iv[:]).CryptBlocks(whole, whole)
				if !bytes.Equal(plain, whole[:len(plain)]) || members[0].length != 701 || members[1].length != 954 {
					t.Fatal("physical member ranges do not reconstruct the original ciphertext")
				}
				head, tail := rarTestEndpoints(volumes[0])
				if _, err := parseRARVolume(head, tail, 0, len(volumes)); !errors.Is(err, ErrUnsupported) {
					t.Fatalf("encrypted archive accepted without password: %v", err)
				}
				if wrong := newRARDecoder([]byte("unrelated-fixture-value")); version == 5 || headers {
					defer wrong.discardPassword()
					if _, err := wrong.parse(t.Context(), head, tail, 0, len(volumes)); !errors.Is(err, ErrUnsupported) {
						t.Fatalf("encrypted archive accepted with wrong password: %v", err)
					}
				}
				corrupt := bytes.Clone(volumes[0])
				corrupt[len(corrupt)-1] ^= 0x80
				head, tail = rarTestEndpoints(corrupt)
				if _, err := d.parse(t.Context(), head, tail, 0, len(volumes)); !errors.Is(err, ErrUnsupported) {
					t.Fatalf("corrupt end header accepted: %v", err)
				}
			})
		}
	}
}

func TestRARKDFBudgetAndCancellation(t *testing.T) {
	d := newRARDecoder([]byte(rarTestPassword))
	t.Cleanup(d.discardPassword)
	d.work = maxRARKDFWork - rar4Rounds
	salt := [8]byte([]byte("saltR4!!"))
	key, err := d.rar4Key(t.Context(), salt)
	if err != nil {
		t.Fatal(err)
	}
	cached, err := d.rar4Key(t.Context(), salt)
	if err != nil || cached != key || d.work != maxRARKDFWork {
		t.Fatalf("identical salts must use the existing derivation: %v", err)
	}
	if _, err := d.rar4Key(t.Context(), [8]byte{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("KDF budget did not stop a new derivation: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := d.rar4Key(ctx, salt); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled derivation returned a result: %v", err)
	}
}

// These are the salt and first stored ciphertext block emitted by the
// RAR 6.24 CLI for a synthetic plaintext and long, synthetic password.
func TestRAR4LongPasswordCipherVector(t *testing.T) {
	decode := func(s string) []byte {
		out, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	d := newRARDecoder([]byte("synthetic-fixture-long-password-to-exercise-legacy-block-mutation"))
	t.Cleanup(d.discardPassword)
	key, err := d.rar4Key(t.Context(), [8]byte(decode("c1b98f686cd34ceb")))
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key.key)
	if err != nil {
		t.Fatal(err)
	}
	got := decode("afe025cd2f5a6517cb73977da1e267da")
	cipher.NewCBCDecrypter(block, key.iv[:]).CryptBlocks(got, got)
	if !bytes.Equal(got, decode("1a45dfa3a34286810142f7810142f281")) {
		t.Fatal("legacy long password did not recover the fixture block")
	}
}
