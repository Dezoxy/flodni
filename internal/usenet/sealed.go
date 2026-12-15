package usenet

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

const sealedManifestVersion = 1

const sealedManifestDomain = "flodni/usenet/sealed-manifest/v1\x00"

var errLockedManifest = errors.New("sealed Usenet manifest is locked")

type sealedManifest struct {
	Version uint8    `json:"version"`
	Records []record `json:"records"`
	Sealed  []byte   `json:"sealed"`
}

func sealedManifestDigest(records []byte) [sha256.Size]byte {
	h := sha256.New()
	_, _ = h.Write([]byte(sealedManifestDomain))
	_, _ = h.Write(records)
	var digest [sha256.Size]byte
	copy(digest[:], h.Sum(nil))
	return digest
}

func (l *Library) encodeManifest(records []record, key *archiveKey) (string, []byte, error) {
	metadata, err := json.Marshal(records)
	if err != nil || len(metadata) > MaxNZBBytes {
		return "", nil, ErrInvalidNZB
	}
	if key == nil {
		return manifestID(metadata), metadata, nil
	}
	if !l.ArchiveKeyReady() || !archiveKeyLength(len(key.key)) {
		return "", nil, ErrUnsupported
	}
	digest := sealedManifestDigest(metadata)
	// The payload length disambiguates AES-128 and AES-256. Neither field
	// is represented in cleartext or included in the release identity.
	var payload [aes.BlockSize + 32]byte
	defer clear(payload[:])
	copy(payload[:aes.BlockSize], key.iv[:])
	copy(payload[aes.BlockSize:], key.key)
	envelope := sealedManifest{
		Version: sealedManifestVersion,
		Records: records,
		Sealed:  l.archiveSeal.Seal(nil, nil, payload[:aes.BlockSize+len(key.key)], digest[:]),
	}
	data, err := json.Marshal(envelope)
	if err != nil || len(data) > MaxNZBBytes {
		return "", nil, ErrInvalidNZB
	}
	return hex.EncodeToString(digest[:]), data, nil
}

func archiveKeyLength(n int) bool { return n == 16 || n == 32 }

func sealedRecords(data []byte, id string, seal cipher.AEAD) ([]record, *archiveKey, error) {
	var envelope sealedManifest
	// Random-nonce GCM prepends a 12-byte nonce and appends a 16-byte tag.
	const overhead = 12 + 16
	if json.Unmarshal(data, &envelope) != nil || envelope.Version != sealedManifestVersion ||
		!archiveKeyLength(len(envelope.Sealed)-overhead-aes.BlockSize) ||
		len(envelope.Records) != 1 || !validManifestLayout(envelope.Records, true) {
		return nil, nil, ErrInvalidNZB
	}
	// Reject duplicate and unknown fields and alternate encodings.
	canonical, err := json.Marshal(envelope)
	if err != nil || !bytes.Equal(canonical, data) {
		return nil, nil, ErrInvalidNZB
	}
	metadata, err := json.Marshal(envelope.Records)
	if err != nil {
		return nil, nil, ErrInvalidNZB
	}
	digest := sealedManifestDigest(metadata)
	if hex.EncodeToString(digest[:]) != id {
		return nil, nil, ErrInvalidNZB
	}
	if seal == nil {
		return nil, nil, errLockedManifest
	}
	payload, err := seal.Open(nil, nil, envelope.Sealed, digest[:])
	if err != nil {
		return nil, nil, errLockedManifest
	}
	defer clear(payload)
	if !archiveKeyLength(len(payload) - aes.BlockSize) {
		return nil, nil, ErrInvalidNZB
	}
	key := &archiveKey{key: bytes.Clone(payload[aes.BlockSize:])}
	copy(key.iv[:], payload[:aes.BlockSize])
	return envelope.Records, key, nil
}
