package library

import (
	"encoding/base32"
	"encoding/hex"
	"net/http"
	"strings"
)

// CanonicalHash spells an info hash in lowercase hex, decoding the 32-character
// base32 form a magnet may carry; anything else comes back trimmed and lowercased.
func CanonicalHash(hash string) string { return canonicalHashKey(hash) }

// canonicalHashKey folds a valid base32 info hash onto its 40-hex spelling so
// one torrent has one lock key and one ownership identity.
func canonicalHashKey(hash string) string {
	h := strings.ToLower(strings.TrimSpace(hash))
	if len(h) != 32 {
		return h
	}
	raw, err := base32.StdEncoding.DecodeString(strings.ToUpper(h))
	if err != nil || len(raw) != 20 {
		return h
	}
	return hex.EncodeToString(raw)
}

// resolveIdentity gives add and inspect one identity for locking, filing and
// cleanup. Check the original magnet without trimming it before scheme validation.
func resolveIdentity(reqHash, reqMagnet string) (hash, magnet string, err error) {
	reqHash = strings.TrimSpace(reqHash)
	if reqHash != "" && !reBareBtih.MatchString(reqHash) {
		return "", "", errf(http.StatusBadRequest, "malformed info hash %q", reqHash)
	}
	hash = canonicalHashKey(reqHash)
	if reqMagnet != "" {
		fromMagnet, normalized, err := normalizeMagnet(reqMagnet)
		if err != nil {
			return "", "", err
		}
		if hash != "" && hash != fromMagnet {
			return "", "", errf(http.StatusBadRequest, "hash_magnet_mismatch: hash and magnet disagree")
		}
		return fromMagnet, normalized, nil
	}
	if hash == "" {
		return "", "", errf(http.StatusBadRequest, "hash or magnet is required")
	}
	return hash, "", nil
}
