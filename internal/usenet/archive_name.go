package usenet

import (
	"strings"
	"unicode/utf8"
)

// archiveVideoName validates the raw member path without cleaning it.
// Only the final component is exposed in the virtual filesystem. The raw path
// is still compared byte for byte across volumes.
func archiveVideoName(name string) (string, error) {
	if name == "" || len(name) > 255 || !utf8.ValidString(name) {
		return "", ErrUnsupported
	}
	parts := strings.Split(strings.ReplaceAll(name, "\\", "/"), "/")
	for _, component := range parts {
		if !safeFlatName(component) || sample.MatchString(component) {
			return "", ErrUnsupported
		}
	}
	base, err := checkVideoName(parts[len(parts)-1])
	if err != nil || base == "" {
		return "", ErrUnsupported
	}
	return base, nil
}
