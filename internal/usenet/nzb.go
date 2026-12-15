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
)

const (
	MaxNZBBytes = 16 << 20
	maxFiles    = 2048
	maxVideos   = 64
	maxSegments = 200_000
)

var (
	ErrInvalidNZB  = errors.New("invalid or oversized NZB")
	ErrUnsupported = errors.New("unsupported Usenet release")
	archiveVolume  = regexp.MustCompile(`(?i)\.(rar|7z|zip|[r-z][0-9]{2,}|[0-9]{3,})$`)
	sample         = regexp.MustCompile(`(?i)(^|[ ._-])sample([ ._-]|$)`)
	yencSuffix     = regexp.MustCompile(`(?i)\s+yenc\b.*$`)
)

// Posted subjects normally quote the filename between a release label and
// yEnc part information. Reject ambiguous video names instead of guessing.
func videoName(subject string) (string, error) {
	if strings.Contains(subject, "{{") {
		return "", ErrUnsupported
	}
	if len(subject) > 4096 {
		return "", ErrInvalidNZB
	}
	parts := strings.SplitN(subject, `"`, 4)
	name := strings.TrimSpace(yencSuffix.ReplaceAllString(subject, ""))
	if len(parts) == 3 {
		name = parts[1]
	} else if len(parts) != 1 {
		return "", ErrInvalidNZB
	}
	// A directly posted video alongside archive volumes may just be a trailer.
	// Reject the whole release before selecting or probing any of its files.
	if archiveVolume.MatchString(strings.TrimSpace(name)) {
		return "", ErrUnsupported
	}
	return checkVideoName(name)
}

func checkVideoName(name string) (string, error) {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".mkv":
	default:
		return "", nil
	}
	if len(name) > 255 || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `/\:"`) ||
		strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.TrimSpace(name) != name {
		return "", ErrInvalidNZB
	}
	if sample.MatchString(name) {
		return "", nil
	}
	return name, nil
}

// parseNZB bounds the number of records while consuming the XML. Wire byte
// counts include encoding overhead and cannot be used to seek decoded data.
func parseNZB(data []byte) ([]record, error) {
	if len(data) > MaxNZBBytes {
		return nil, ErrInvalidNZB
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	var records []record
	var stack []string
	var name string
	var ids map[int]string
	seen := make(map[string]bool)
	files, segments := 0, 0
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
				root = true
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
			case "nzb", "nzb/head", "nzb/file/groups", "nzb/file/groups/group", "nzb/file/segments":
			case "nzb/head/meta":
				if strings.EqualFold(strings.TrimSpace(attrs["type"]), "password") {
					return nil, ErrUnsupported
				}
			case "nzb/file":
				files++
				subject := attrs["subject"]
				if files > maxFiles || subject == "" {
					return nil, ErrInvalidNZB
				}
				name, err = videoName(subject)
				if err != nil {
					return nil, err
				}
				ids = make(map[int]string)
			case "nzb/file/segments/segment":
				segments++
				if raw, ok := attrs["bytes"]; ok {
					if size, err := strconv.ParseUint(raw, 10, 64); err != nil || size == 0 {
						return nil, ErrInvalidNZB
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
			stack = stack[:len(stack)-1]
			if t.Name.Local == "file" {
				if len(ids) == 0 {
					return nil, ErrInvalidNZB
				}
				ordered := make([]string, len(ids))
				for i := range ordered {
					if ids[i+1] == "" {
						return nil, ErrInvalidNZB
					}
					ordered[i] = ids[i+1]
				}
				if name != "" {
					if len(records) >= maxVideos {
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
		case xml.CharData:
			if len(bytes.TrimSpace(t)) != 0 && (len(stack) == 0 || stack[len(stack)-1] != "meta" && stack[len(stack)-1] != "group") {
				return nil, ErrInvalidNZB
			}
		}
	}
	if !root || files == 0 {
		return nil, ErrInvalidNZB
	}
	if len(records) == 0 {
		return nil, ErrUnsupported
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Name < records[j].Name })
	return records, nil
}
