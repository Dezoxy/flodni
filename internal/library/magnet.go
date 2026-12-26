package library

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// BuildMagnet creates a magnet URL from an info hash and optional trackers.
func BuildMagnet(infoHash, name string, trackers []string) string {
	magnet := fmt.Sprintf("magnet:?xt=urn:btih:%s", infoHash)
	if name != "" {
		magnet += fmt.Sprintf("&dn=%s", url.QueryEscape(name))
	}
	for _, tr := range trackers {
		magnet += fmt.Sprintf("&tr=%s", url.QueryEscape(tr))
	}
	return magnet
}

// DefaultTrackers returns the fallback tracker list.
func DefaultTrackers() []string {
	return []string{
		"udp://tracker.opentrackr.org:1337/announce",
		"udp://open.stealth.si:80/announce",
		"udp://tracker.torrent.eu.org:451/announce",
		"udp://exodus.desync.com:6969/announce",
		"udp://tracker.openbittorrent.com:6969/announce",
	}
}

// HashFromMagnet reports the same lowercase hex identity as add and inspect.
func HashFromMagnet(magnet string) string {
	hash, _, _ := normalizeMagnet(magnet)
	return hash
}

// CheckMagnet accepts an absent magnet for a hash-only request. The in-process
// engine caller has admin rights, so validate the scheme before any engine call.
func CheckMagnet(magnet string) error {
	if magnet == "" {
		return nil
	}
	_, _, err := normalizeMagnet(magnet)
	return err
}

// Validate the ASCII alphabet before case folding. Unicode lookalikes can
// otherwise become valid Base32 letters.
const btihPattern = `([0-9a-fA-F]{40}|[a-zA-Z2-7]{32})`

var (
	reBareBtih = regexp.MustCompile(`^` + btihPattern + `$`)
	reBtih     = regexp.MustCompile(`^(?i:urn:btih:)` + btihPattern + `$`)
	reBtmh     = regexp.MustCompile(`^urn:btmh:1220[0-9a-fA-F]{64}$`)
)

// normalizeMagnet checks every xt, including those GoStorm sees after replacing
// &amp; with &. Keep a literal xt in the original query (ADR 0004). Rewrite only
// the identity fields: re-encoding a tracker URL could change its credentials.
func normalizeMagnet(magnet string) (string, string, error) {
	u, err := url.Parse(magnet)
	if err != nil || !strings.EqualFold(u.Scheme, "magnet") || u.Opaque != "" || u.Host != "" || u.User != nil || u.Path != "" {
		return "", "", errf(http.StatusBadRequest, "only a magnet: link is accepted, not a URL or a path")
	}
	var hash, supplementary string
	literal := false
	fields := strings.Split(u.RawQuery, "&")
	for i, field := range fields {
		escaped := i > 0 && strings.HasPrefix(field, "amp;")
		if escaped {
			field = strings.TrimPrefix(field, "amp;")
		}
		key, value, _ := strings.Cut(field, "=")
		decoded, _ := url.QueryUnescape(key)
		if !strings.EqualFold(decoded, "xt") {
			// A second raw identity hidden in a name must not disagree with
			// the query parser, even when it follows the actual xt.
			lower := strings.ToLower(field)
			if strings.Contains(lower, "xt=urn:btih:") || strings.Contains(lower, "xt=urn:btmh:") {
				return "", "", errf(http.StatusBadRequest, "ambiguous magnet identity")
			}
			continue
		}
		// GoStorm uses only the first xt. Retain a hybrid's supplementary
		// SHA-256 multihash verbatim, without claiming to verify its content.
		if literal && key == "xt" && reBtmh.MatchString(value) {
			if supplementary != "" && !strings.EqualFold(supplementary, value) {
				return "", "", errf(http.StatusBadRequest, "magnet names two different v2 hashes")
			}
			supplementary = value
			continue
		}
		match := reBtih.FindStringSubmatch(value)
		if key != "xt" || match == nil {
			return "", "", errf(http.StatusBadRequest, "magnet's xt must be urn:btih: and a 40-hex or 32-base32 info hash")
		}
		next := canonicalHashKey(match[1])
		if hash != "" && hash != next {
			return "", "", errf(http.StatusBadRequest, "magnet names two different info hashes")
		}
		hash = next
		fields[i] = "xt=urn:btih:" + hash
		if escaped {
			fields[i] = "amp;" + fields[i]
		} else {
			literal = true
		}
	}
	if !literal {
		return "", "", errf(http.StatusBadRequest, "magnet carries no info hash")
	}
	return hash, strings.Replace(magnet, u.RawQuery, strings.Join(fields, "&"), 1), nil
}
