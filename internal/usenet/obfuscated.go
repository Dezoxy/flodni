package usenet

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

var (
	opaqueName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	par2IndexName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.(?i:par2)$`)
	par2Volume    = regexp.MustCompile(`(?i)(^|[ ._-])vol[0-9]`)
)

// postedName accepts legacy release labels and free text after yEnc.
// Identification requires the whole raw subject to describe just one
// token, with optional quotes and a matching part count.
func identificationSubject(raw, name string, parts int) bool {
	if strings.HasPrefix(raw, `"`) {
		name = `"` + name + `"`
	}
	tail, ok := strings.CutPrefix(raw, name)
	return ok && (tail == "" || strings.EqualFold(tail, " yEnc") ||
		strings.EqualFold(tail, fmt.Sprintf(" yEnc (1/%d)", parts)))
}

// EnableObfuscatedIdentification opts in at startup, before sharing the library.
func (l *Library) EnableObfuscatedIdentification() {
	l.identifyObfuscated = true
}

func opaqueMismatch() error {
	return rejection{reason: reasonNZBNoVideo, detail: detailOpaque, cause: ErrUnsupported}
}

// fetchPAR2Index accepts a single complete verified article. A provider
// error keeps its classification instead of becoming a layout rejection.
func (l *Library) fetchPAR2Index(ctx context.Context, id string) (par2Index, error) {
	a, err := l.source.Fetch(ctx, id)
	if err != nil {
		return par2Index{}, fmt.Errorf("probe PAR2 index: %w", err)
	}
	if a.Size <= 0 || a.Size > maxPAR2IndexBytes || !validPart(a, 0, 1, a.Size, a.Size) {
		return par2Index{}, reject(reasonBoundaryGeometry, ErrUnsupported)
	}
	index, err := parsePAR2Index(a.Data)
	if err != nil {
		return par2Index{}, opaqueMismatch()
	}
	return index, nil
}
