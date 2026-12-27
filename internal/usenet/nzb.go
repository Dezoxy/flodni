package usenet

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	MaxNZBBytes          = 16 << 20
	maxFiles             = 2048
	maxVideos            = 64
	maxVolumes           = 128
	maxSegments          = 200_000
	standardNZBNamespace = "http://www.newzbin.com/DTD/2003/nzb"
	archiveSuffix        = `rar|7z|zip|tar|gz|tgz|bz2|xz|zst|cab|arj|iso|[r-z][0-9]+|[0-9]{3,}`
)

var (
	ErrInvalidNZB  = errors.New("invalid or oversized NZB")
	ErrUnsupported = errors.New("unsupported Usenet release")
	archiveVolume  = regexp.MustCompile(`(?i)\.(` + archiveSuffix + `)$`)
	rarName        = regexp.MustCompile(`(?i)^(.+?)\.(?:(?:part([0-9]+)\.)?rar|r([0-9]{2})|(?-i:[sS])([0-9]{2}))$`)
	sample         = regexp.MustCompile(`(?i)(^|[ ._-])sample([ ._-]|$)`)
	yencSuffix     = regexp.MustCompile(`(?i)\s+yenc\b.*$`)
	countedMarker  = regexp.MustCompile(`(?i)^\[[0-9]+/[0-9]+\] | [0-9]+ bytes yenc\b`)
	countedHead    = regexp.MustCompile(`(?i)^(?:\[([0-9]{1,6})/([0-9]{1,6})\] (?:- )?)?(.+?)(?: ([0-9]{1,19}) bytes)?$`)
	countedTail    = regexp.MustCompile(`(?i)^ yenc \(([0-9]{1,6})/([0-9]{1,6})\)$`)
	sidecarTail    = regexp.MustCompile(`(?i)^ +yenc(?: +(?:-|\([0-9]+/[0-9]+\)|\[[0-9]+/[0-9]+\]|[0-9]+(?: bytes)?|\[[0-9]+ bytes\]))* *$`)
	countedToken   = regexp.MustCompile(`^[\pL\pN][\pL\pN._-]*$`)
	countedSidecar = regexp.MustCompile(`(?i)(?:\.(?:nfo|sfv)|(?:\.vol[0-9]+\+[0-9]+)?\.par2)$`)
	dottedLabel    = regexp.MustCompile(`(?i)^\.(?:(?:19|20)[0-9]{2}|x26[45])\.$`)
	embeddedSuffix = regexp.MustCompile(`(?i)\.(?:mkv|mp4|nfo|sfv|par2|` + archiveSuffix + `)[^\pL\pN]`)
)

// Posted subjects normally quote the filename between a release label and
// yEnc part information. Reject ambiguous video names instead of guessing.
func postedName(subject string) (string, error) {
	if strings.Contains(subject, "{{") {
		return "", reject(reasonNZBSubject, ErrUnsupported)
	}
	if len(subject) > 4096 {
		return "", ErrInvalidNZB
	}
	parts := strings.SplitN(subject, `"`, 4)
	if len(parts) == 3 {
		return parts[1], nil
	}
	if len(parts) != 1 {
		return "", ErrInvalidNZB
	}
	if suffix := yencSuffix.FindStringIndex(subject); suffix != nil {
		if countedMarker.MatchString(subject) {
			return countedName(subject[:suffix[0]], subject[suffix[0]:])
		}
		subject = subject[:suffix[0]]
	}
	return strings.TrimSpace(subject), nil
}

// Match the whole unquoted post before removing a counter or byte count.
// Only one flat token may occupy the filename position. These numbers never
// supply segment order, RAR volume order or decoded byte offsets.
func countedName(head, tail string) (string, error) {
	m := countedHead.FindStringSubmatch(head)
	if m == nil {
		return "", reject(reasonNZBSubject, ErrUnsupported)
	}
	// A sidecar can include the protected filename.
	name := m[3]
	stem := countedSidecar.ReplaceAllString(name, "")
	// Ignore counter padding only when checking a skipped sidecar for safety.
	// Keep the original token for extraction and password handling below.
	flat := name
	if stem != name && m[1] != "" && strings.HasPrefix(name, " ") {
		flat = strings.TrimLeft(name, " ")
		flat = strings.TrimLeft(strings.TrimPrefix(flat, "- "), " ")
	}
	if !safeFlatName(flat) || hasEmbeddedSuffix(stem) {
		return "", reject(reasonNZBSubject, ErrUnsupported)
	}
	part := countedTail.FindStringSubmatch(tail)
	valid := countedToken.MatchString(name) && part != nil &&
		validPostCount(part[1], part[2], maxSegments) &&
		(m[1] == "" || validPostCount(m[1], m[2], maxFiles))
	if m[4] != "" {
		size, err := strconv.ParseInt(m[4], 10, 64)
		valid = valid && err == nil && size > 0
	}
	if !valid && stem != name && sidecarTail.MatchString(tail) {
		// Numeric decorations are harmless on a skipped sidecar. Retain the
		// original head so the password and selection rules do not change.
		return strings.TrimSpace(head), nil
	}
	if !valid {
		return "", reject(reasonNZBSubject, ErrUnsupported)
	}
	return name, nil
}

// Dotted years and codec labels look like archive volumes. Keep the final
// dot for the next check so .2025.x265.001. still catches the split suffix.
func hasEmbeddedSuffix(name string) bool {
	for {
		loc := embeddedSuffix.FindStringIndex(name)
		if loc == nil {
			return false
		}
		if !dottedLabel.MatchString(name[loc[0]:loc[1]]) {
			return true
		}
		name = name[loc[1]-1:]
	}
}

func validPostCount(index, total string, limit int) bool {
	i, _ := strconv.Atoi(index) // Both captures are at most six decimal digits.
	n, _ := strconv.Atoi(total)
	return i > 0 && i <= n && n <= limit
}

func safeFlatName(name string) bool {
	return name != "" && len(name) <= 255 && !strings.HasPrefix(name, ".") &&
		!strings.ContainsAny(name, `/\:"`) && strings.IndexFunc(name, unicode.IsControl) < 0 &&
		strings.TrimSpace(name) == name
}

func checkVideoName(name string) (string, error) {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".mkv":
	default:
		return "", nil
	}
	if !safeFlatName(name) {
		return "", ErrInvalidNZB
	}
	if sample.MatchString(name) {
		return "", nil
	}
	return name, nil
}

// Called only for skipped, safe non-sidecars. Video suffixes here are
// excluded samples. A less identifiable name takes priority in either order.
func skippedNameDetail(current rejectionDetail, extension string) rejectionDetail {
	switch {
	case current == detailOpaque:
		return current
	case extension == ".mp4" || extension == ".mkv":
		if current == detailSidecarsOnly {
			return detailSamplesOnly
		}
		return current
	case len(extension) < 2 || strings.IndexFunc(extension, unicode.IsSpace) >= 0:
		return detailOpaque
	default:
		return detailUnknownSuffix
	}
}

// orderedRAR accepts one family. Modern sets start at part1.rar and old
// sets start at .rar, followed by .r00 through .r99 and optionally .s00
// through .s26. Place whole records by number to reject gaps and aliases.
func orderedRAR(records []record, allowExtended bool) ([]record, error) {
	const oldRARCount = 101 // .rar and .r00 through .r99
	if len(records) < 2 || len(records) > maxVolumes {
		return nil, reject(reasonNZBArchiveVolumes, ErrUnsupported)
	}
	out := make([]record, len(records))
	var base string
	var modern bool
	for i, r := range records {
		match := rarName.FindStringSubmatch(r.Name)
		if match == nil || !safeFlatName(r.Name) {
			return nil, reject(reasonNZBArchiveVolumes, ErrUnsupported)
		}
		if i == 0 {
			base, modern = match[1], match[2] != ""
		} else if !strings.EqualFold(base, match[1]) || modern != (match[2] != "") {
			return nil, reject(reasonNZBArchiveVolumes, ErrUnsupported)
		}
		// Keep the longer legacy layout limited to one exact, untagged
		// family without skipped unknown files or ambiguous embedded names.
		if !modern && len(records) > oldRARCount &&
			(!allowExtended || match[1] != base || !safeFlatName(base) || hasEmbeddedSuffix(r.Name)) {
			return nil, reject(reasonNZBArchiveVolumes, ErrUnsupported)
		}
		n := 1
		if modern {
			part, err := strconv.Atoi(match[2])
			if err != nil {
				return nil, reject(reasonNZBArchiveVolumes, ErrUnsupported)
			}
			n = part
		} else if match[3] != "" {
			suffix, _ := strconv.Atoi(match[3]) // exactly two digits
			n = suffix + 2
		} else if match[4] != "" {
			suffix, _ := strconv.Atoi(match[4]) // exactly two digits
			n = oldRARCount + 1 + suffix
		}
		if n < 1 || n > len(out) || out[n-1].Name != "" {
			return nil, reject(reasonNZBArchiveVolumes, ErrUnsupported)
		}
		out[n-1] = r
	}
	return out, nil
}

func parseNZB(data []byte) ([]record, error) {
	var admission nzbAdmission
	return admission.parse(data, false)
}

// nzbAdmission holds the proof requirement and temporary password separately
// from the records used for manifest encoding and release identity.
type nzbAdmission struct {
	identifyObfuscated bool
	indexID            string
	verifyPlain        bool
	password           []byte
}

func (a *nzbAdmission) reset() {
	clear(a.password)
	a.password = nil
	a.verifyPlain = false
	a.indexID = ""
}

// parse bounds the number of records while consuming the XML. Wire byte
// counts include encoding overhead and cannot be used to seek decoded data.
// The admission fields are set only after validation succeeds.
func (a *nzbAdmission) parse(data []byte, acceptPassword bool) ([]record, error) {
	a.reset()
	if len(data) > MaxNZBBytes {
		return nil, ErrInvalidNZB
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	var records []record
	var archive, passwordTag, otherFile bool
	var collectPassword bool
	var password [maxRARPasswordBytes]byte
	var passwordLen int
	var rootSpace, headSpace string
	if acceptPassword {
		defer clear(password[:])
	}
	var stack []string
	var name, subject, posted string
	var opaqueFile, indexFile bool
	var opaqueIDs []string
	var indexID string
	var ids map[int]string
	seen := make(map[string]bool)
	var files, segments, sfvSidecars, nfoSidecars int
	noVideo := detailSidecarsOnly
	root := false
	for {
		token, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, ErrInvalidNZB
		}
		switch t := token.(type) {
		case xml.StartElement:
			if len(stack) == 0 {
				if root || t.Name.Local != "nzb" {
					return nil, ErrInvalidNZB
				}
				root, rootSpace = true, t.Name.Space
			}
			attrs := make(map[string]string)
			for _, a := range t.Attr {
				if _, exists := attrs[a.Name.Local]; exists {
					return nil, ErrInvalidNZB
				}
				attrs[a.Name.Local] = a.Value
			}
			stack = append(stack, t.Name.Local)
			switch strings.Join(stack, "/") {
			case "nzb", "nzb/file/groups", "nzb/file/groups/group", "nzb/file/segments":
			case "nzb/head":
				headSpace = t.Name.Space
			case "nzb/head/meta":
				if strings.EqualFold(strings.TrimSpace(attrs["type"]), "password") {
					if passwordTag {
						return nil, reject(reasonNZBPassword, ErrUnsupported)
					}
					passwordTag = true
					// The legacy tag check still requires proof for clear content.
					// An encrypted candidate may supply exactly this text node.
					collectPassword = acceptPassword && (rootSpace == "" || rootSpace == standardNZBNamespace) &&
						headSpace == rootSpace && t.Name.Space == rootSpace &&
						len(t.Attr) == 1 && t.Attr[0].Name == (xml.Name{Local: "type"}) && t.Attr[0].Value == "password"
				}
			case "nzb/file":
				files++
				subject = attrs["subject"]
				if files > maxFiles || subject == "" {
					return nil, ErrInvalidNZB
				}
				posted, err = postedName(subject)
				if err != nil {
					return nil, err
				}
				name = posted
				opaqueFile, indexFile = false, false
				if archiveVolume.MatchString(strings.TrimSpace(posted)) {
					if !safeFlatName(posted) {
						return nil, ErrInvalidNZB
					}
				} else {
					name, err = checkVideoName(posted)
					if err != nil {
						return nil, err
					}
					if name == "" {
						switch extension := strings.ToLower(path.Ext(posted)); {
						case !safeFlatName(posted):
							otherFile = true
							noVideo = detailOpaque
						case extension == ".par2":
							indexFile = a.identifyObfuscated && par2IndexName.MatchString(posted) &&
								!par2Volume.MatchString(posted) && !par2Sample.MatchString(posted)
						case extension == ".sfv":
							sfvSidecars++
						case extension == ".nfo":
							nfoSidecars++
						default:
							otherFile = true
							noVideo = skippedNameDetail(noVideo, extension)
							opaqueFile = a.identifyObfuscated && extension == "" && opaqueName.MatchString(posted) && !par2Sample.MatchString(posted)
						}
					}
				}
				ids = make(map[int]string)
			case "nzb/file/segments/segment":
				segments++
				if raw, ok := attrs["bytes"]; ok {
					size, err := strconv.ParseUint(raw, 10, 64)
					if err != nil || size == 0 {
						return nil, ErrInvalidNZB
					}
					if size > maxPAR2IndexBytes {
						indexFile = false
					}
				}
				n, err := strconv.Atoi(attrs["number"])
				if err != nil || n < 1 || n > maxSegments || segments > maxSegments || ids[n] != "" {
					return nil, ErrInvalidNZB
				}
				var segment struct {
					ID    string    `xml:",chardata"`
					Child *struct{} `xml:",any"`
				}
				if d.DecodeElement(&segment, &t) != nil || segment.Child != nil {
					return nil, ErrInvalidNZB
				}
				stack = stack[:len(stack)-1]
				id := strings.TrimSpace(segment.ID)
				if len(id) != len(segment.ID) {
					id = strings.Clone(id)
				}
				if !validMessageID(id) || seen[id] {
					return nil, ErrInvalidNZB
				}
				seen[id] = true
				ids[n] = id
			default:
				return nil, ErrInvalidNZB
			}
		case xml.EndElement:
			if collectPassword && t.Name.Local == "meta" {
				collectPassword = false
			}
			stack = stack[:len(stack)-1]
			if t.Name.Local == "file" {
				if len(ids) == 0 {
					return nil, ErrInvalidNZB
				}
				ordered := make([]string, len(ids))
				for i := range ordered {
					if ids[i+1] == "" {
						return nil, reject(reasonNZBSegmentGap, ErrInvalidNZB)
					}
					ordered[i] = ids[i+1]
				}
				if (opaqueFile || indexFile) && identificationSubject(subject, posted, len(ordered)) {
					if opaqueFile {
						opaqueIDs = ordered
					} else if len(ordered) == 1 {
						indexID = ordered[0]
					}
				}
				if name != "" {
					// An apparent video next to an archive may be a trailer.
					if len(records) == 0 {
						archive = archiveVolume.MatchString(name)
					} else if archive != archiveVolume.MatchString(name) {
						return nil, reject(reasonNZBMixedLayout, ErrUnsupported)
					}
					if archive && len(records) >= maxVolumes || !archive && len(records) >= maxVideos {
						return nil, ErrInvalidNZB
					}
					for _, r := range records {
						if strings.EqualFold(name, r.Name) {
							return nil, ErrInvalidNZB
						}
					}
					records = append(records, record{Name: strings.Clone(name), IDs: ordered})
				}
			}
		case xml.Comment, xml.Directive, xml.ProcInst:
			if collectPassword {
				collectPassword, passwordLen = false, 0
				clear(password[:])
			}
		case xml.CharData:
			if collectPassword {
				if len(t) > len(password)-passwordLen {
					collectPassword, passwordLen = false, 0
					clear(password[:])
				} else {
					passwordLen += copy(password[passwordLen:], t)
				}
			}
			if len(bytes.TrimSpace(t)) != 0 && (len(stack) == 0 || stack[len(stack)-1] != "meta" && stack[len(stack)-1] != "group") {
				return nil, ErrInvalidNZB
			}
		}
	}
	if !root || files == 0 {
		return nil, ErrInvalidNZB
	}
	if len(records) == 0 {
		// Only a fully validated two-file declaration can trigger an index
		// probe. Neither the opaque name nor the index enters the manifest.
		if files == 2 && !passwordTag && opaqueIDs != nil && indexID != "" {
			a.indexID, a.verifyPlain = indexID, true
			return []record{{IDs: opaqueIDs}}, nil
		}
		return nil, rejection{reason: reasonNZBNoVideo, detail: noVideo, cause: ErrUnsupported}
	}
	if passwordTag && (otherFile || sfvSidecars > 1 || nfoSidecars > 1 || !archive && len(records) != 1) {
		return nil, reject(reasonNZBPassword, ErrUnsupported)
	}
	if archive {
		ordered, err := orderedRAR(records, !passwordTag && !otherFile)
		if err != nil {
			return nil, err
		}
		records = ordered
		value := password[:passwordLen]
		if len(value) != 0 && utf8.Valid(value) && utf8.RuneCount(value) <= maxRARPasswordChars &&
			bytes.IndexByte(value, 0) < 0 {
			a.password = bytes.Clone(value)
		}
	} else {
		sort.Slice(records, func(i, j int) bool { return records[i].Name < records[j].Name })
	}
	a.verifyPlain = passwordTag
	return records, nil
}
