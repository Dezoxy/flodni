package usenet

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"math/bits"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	rar4Rounds          = 1 << 18
	maxRAR5KDF          = 20
	maxRARKDFWork       = 1 << 22
	maxRARPasswordChars = 127
	maxRARPasswordBytes = maxRARPasswordChars * utf8.UTFMax
)

type archiveKey struct {
	key []byte
	iv  [aes.BlockSize]byte
}

func (k *archiveKey) equal(other *archiveKey) bool {
	if k == nil || other == nil {
		return k == other
	}
	return hmac.Equal(k.key, other.key) && hmac.Equal(k.iv[:], other.iv[:])
}

type rar5Salt struct {
	salt [16]byte
	log2 byte
}

type rar5Secret struct {
	key   [32]byte
	check [12]byte
}

// A decoder is shared by the volume workers within one admission.
type rarDecoder struct {
	password []byte
	kdfSlot  chan struct{}
	work     int
	rar4     map[[8]byte]*archiveKey
	rar5     map[rar5Salt]*rar5Secret
}

func newRARDecoder(password []byte) *rarDecoder {
	d := &rarDecoder{}
	if len(password) == 0 || len(password) > maxRARPasswordBytes || !utf8.Valid(password) ||
		utf8.RuneCount(password) > maxRARPasswordChars || bytes.IndexByte(password, 0) >= 0 {
		return d
	}
	d.password = bytes.Clone(password)
	d.kdfSlot = make(chan struct{}, 1)
	d.rar4 = make(map[[8]byte]*archiveKey)
	d.rar5 = make(map[rar5Salt]*rar5Secret)
	return d
}

// discardPassword is called after all volume workers have stopped.
func (d *rarDecoder) discardPassword() {
	clear(d.password)
	d.password = nil
}

func (d *rarDecoder) lockKDF(ctx context.Context) error {
	if d == nil || len(d.password) == 0 {
		return reject(reasonArchivePassword, ErrUnsupported)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case d.kdfSlot <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-d.kdfSlot
			return err
		}
		return nil
	}
}

func (d *rarDecoder) reserveKDF(rounds int) bool {
	if rounds > maxRARKDFWork-d.work {
		return false
	}
	d.work += rounds
	return true
}

func (d *rarDecoder) rar4Key(ctx context.Context, salt [8]byte) (*archiveKey, error) {
	if err := d.lockKDF(ctx); err != nil {
		return nil, err
	}
	defer func() { <-d.kdfSlot }()
	if cached := d.rar4[salt]; cached != nil {
		return cached, nil
	}
	if !d.reserveKDF(rar4Rounds) {
		return nil, reject(reasonArchiveKDF, ErrUnsupported)
	}
	key, err := deriveRAR4(ctx, d.password, salt)
	if err != nil {
		return nil, err
	}
	d.rar4[salt] = key
	return key, nil
}

func deriveRAR4(ctx context.Context, password []byte, salt [8]byte) (*archiveKey, error) {
	material := make([]byte, 0, len(password)*2+len(salt))
	for len(password) > 0 {
		r, n := utf8.DecodeRune(password)
		password = password[n:]
		if r <= 0xffff {
			material = binary.LittleEndian.AppendUint16(material, uint16(r))
		} else {
			hi, lo := utf16.EncodeRune(r)
			material = binary.LittleEndian.AppendUint16(material, uint16(hi))
			material = binary.LittleEndian.AppendUint16(material, uint16(lo))
		}
	}
	material = append(material, salt[:]...)
	defer clear(material)

	hash := sha1.New()
	var raw [sha1.Size]byte
	var counter [4]byte
	k := archiveKey{key: make([]byte, 16)}
	for round, offset := 0, 0; round < rar4Rounds; round++ {
		if round%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		_, _ = hash.Write(material)
		// The legacy SHA-1 implementation replaces full input blocks with
		// the final 16 words of its message schedule. Bytes that complete
		// an already buffered block are left intact.
		if len(material) >= 64 {
			for at := 64 - offset%64; at+64 <= len(material); at += 64 {
				rar4MixBlock(material[at : at+64])
			}
			offset += len(material) + 3
		}
		binary.LittleEndian.PutUint32(counter[:], uint32(round))
		_, _ = hash.Write(counter[:3])
		if round%(rar4Rounds/16) == 0 {
			digest := hash.Sum(raw[:0])
			k.iv[round/(rar4Rounds/16)] = digest[sha1.Size-1]
		}
	}
	digest := hash.Sum(raw[:0])
	for i := 0; i < len(k.key); i += 4 {
		word := binary.BigEndian.Uint32(digest[i:])
		binary.LittleEndian.PutUint32(k.key[i:], word)
	}
	return &k, nil
}

func rar4MixBlock(block []byte) {
	var words [80]uint32
	for i := range 16 {
		words[i] = binary.BigEndian.Uint32(block[4*i:])
	}
	for i := 16; i < len(words); i++ {
		words[i] = bits.RotateLeft32(words[i-3]^words[i-8]^words[i-14]^words[i-16], 1)
	}
	for i, word := range words[64:] {
		binary.LittleEndian.PutUint32(block[4*i:], word)
	}
}

func (d *rarDecoder) rar5Key(ctx context.Context, salt rar5Salt, check []byte) (*rar5Secret, error) {
	if salt.log2 > maxRAR5KDF || len(check) != 12 {
		return nil, reject(reasonArchiveEncryption, ErrUnsupported)
	}
	sum := sha256.Sum256(check[:8])
	if !hmac.Equal(check[8:], sum[:4]) {
		return nil, reject(reasonArchiveEncryption, ErrUnsupported)
	}
	if err := d.lockKDF(ctx); err != nil {
		return nil, err
	}
	defer func() { <-d.kdfSlot }()
	secret := d.rar5[salt]
	if secret == nil {
		rounds := 1 << salt.log2
		if !d.reserveKDF(rounds + 32) {
			return nil, reject(reasonArchiveKDF, ErrUnsupported)
		}
		var err error
		secret, err = deriveRAR5(ctx, d.password, salt.salt, rounds)
		if err != nil {
			return nil, err
		}
		d.rar5[salt] = secret
	}
	if !hmac.Equal(check, secret.check[:]) {
		return nil, reject(reasonArchivePasswordBad, ErrUnsupported)
	}
	return secret, nil
}

func deriveRAR5(ctx context.Context, password []byte, salt [16]byte, rounds int) (*rar5Secret, error) {
	prf := hmac.New(sha256.New, password)
	_, _ = prf.Write(salt[:])
	_, _ = prf.Write([]byte{0, 0, 0, 1})
	var previous, combined [sha256.Size]byte
	prf.Sum(previous[:0])
	combined = previous
	result := &rar5Secret{}
	for round := 1; round <= rounds+32; round++ {
		if round%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		if round == rounds {
			result.key = combined
		}
		if round == rounds+32 {
			break
		}
		prf.Reset()
		_, _ = prf.Write(previous[:])
		prf.Sum(previous[:0])
		for i, b := range previous {
			combined[i] ^= b
		}
	}
	for i, b := range combined {
		result.check[i%8] ^= b
	}
	sum := sha256.Sum256(result.check[:8])
	copy(result.check[8:], sum[:4])
	return result, nil
}

// Open just one CBC header. The first block reveals its logical length.
// Only the aligned ciphertext for that header is decrypted.
func openRARHeader(data []byte, key *archiveKey, headerSize func([]byte) int) ([]byte, int) {
	if len(data) < aes.BlockSize {
		return nil, 0
	}
	block, err := aes.NewCipher(key.key)
	if err != nil {
		return nil, 0
	}
	mode := cipher.NewCBCDecrypter(block, key.iv[:])
	var first [aes.BlockSize]byte
	mode.CryptBlocks(first[:], data[:aes.BlockSize])
	size := headerSize(first[:])
	if size <= 0 || size > len(data) {
		return nil, 0
	}
	aligned := (size + aes.BlockSize - 1) &^ (aes.BlockSize - 1)
	if aligned > len(data) {
		return nil, 0
	}
	plain := make([]byte, aligned)
	copy(plain, first[:])
	mode.CryptBlocks(plain[aes.BlockSize:], data[aes.BlockSize:aligned])
	return plain[:size], aligned
}
