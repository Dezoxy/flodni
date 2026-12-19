package usenet

import (
	"context"
	"sync"
	"sync/atomic"
)

// A span selects decoded bytes [Offset, Offset+Length) of one physical
// yEnc file. The logical file concatenates these ranges in volume order.
type span struct {
	Size   int64    `json:"size"`
	Stride int64    `json:"stride"`
	IDs    []string `json:"ids"`
	Offset int64    `json:"offset"`
	Length int64    `json:"length"`
}

// Bound Size by the article count before doing any offset arithmetic.
func (s span) validSize() bool {
	return validGeometry(s.Size, s.Stride, len(s.IDs)) && s.Offset >= 0 && s.Length > 0 && s.Length <= s.Size-s.Offset
}

func (s span) memberBoundary(a Article, logicalStart int64) verifiedBoundary {
	start := max(s.Offset, a.Begin)
	end := min(s.Offset+s.Length, a.Begin+int64(len(a.Data)))
	if start >= end {
		return verifiedBoundary{}
	}
	return verifiedBoundary{offset: logicalStart + (start - s.Offset), data: a.Data[start-a.Begin : end-a.Begin]}
}

func (l *Library) probeArchive(parent context.Context, volumes []record, admission nzbAdmission, retain func(int, verifiedBoundary)) (record, *archiveKey, error) {
	if len(volumes) < 2 || len(volumes) > maxVolumes {
		return record{}, nil, reject(reasonArchiveSpan, ErrUnsupported)
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	media := record{Spans: make([]span, len(volumes))}
	decoder := newRARDecoder(admission.password)
	defer decoder.discardPassword()
	var memberKey *archiveKey
	var memberName string
	var version int
	var packed int64
	var ends verifiedBoundaries
	var verifyMP4 bool
	var remaining atomic.Int64
	probe := func(i int) error {
		v := &volumes[i]
		first, last, err := l.probe(ctx, v, nzbAdmission{})
		if err != nil {
			return err
		}
		m, err := decoder.parse(ctx, first, last, i, len(volumes))
		if err != nil {
			return err
		}
		s := span{Size: v.Size, Stride: v.Stride, IDs: v.IDs, Offset: m.offset, Length: m.length}
		if !s.validSize() || s.Offset == 0 {
			return reject(reasonArchiveSpan, ErrUnsupported)
		}
		if i == 0 {
			name, err := archiveVideoName(m.name)
			if err != nil || name == "" || (m.version != 4 && m.version != 5) || s.Offset >= int64(len(first.Data)) {
				return reject(reasonArchiveMember, ErrUnsupported)
			}
			packed = packedMemberSize(m.size, m.crypt)
			if packed == 0 || s.Length > packed {
				return reject(reasonArchiveSpan, ErrUnsupported)
			}
			boundary := s.memberBoundary(first, 0)
			head, err := decryptMemberBoundary(m.crypt, boundary, m.size)
			if err != nil || !videoMagic(name, head.data) {
				return reject(reasonBoundaryVideo, ErrUnsupported)
			}
			if admission.verifyPlain {
				if isMatroska(name) {
					if err := verifyPlainVideo(name, m.size, verifiedBoundaries{head}); err != nil {
						return err
					}
				} else {
					ends[0] = head
					verifyMP4 = true
				}
			}
			media.Name, media.Size, memberKey = name, m.size, m.crypt
			version, memberName = m.version, m.name
			remaining.Store(packed)
			if retain != nil {
				retain(windowHead, boundary)
			}
		}
		if m.name != memberName || m.version != version || m.size != media.Size || !memberKey.equal(m.crypt) {
			return reject(reasonArchiveMember, ErrUnsupported)
		}
		if remaining.Add(-s.Length) < 0 {
			return reject(reasonArchiveSpan, ErrUnsupported)
		}
		if (verifyMP4 || retain != nil) && i == len(volumes)-1 {
			// The final span's position follows from the packed length,
			// including any padding after the logical end of the video.
			boundary := s.memberBoundary(last, packed-s.Length)
			if verifyMP4 {
				ends[1], err = decryptMemberBoundary(memberKey, boundary, media.Size)
				if err != nil {
					return err
				}
			}
			if retain != nil {
				retain(windowTail, boundary)
			}
		}
		media.Spans[i] = s
		return nil
	}

	// Establish the member identity and signature before spending any other
	// connections. The remaining probes write disjoint slots in volume order.
	if err := probe(0); err != nil {
		return record{}, nil, err
	}
	var next atomic.Int32
	var workers sync.WaitGroup
	// Bound simultaneous volume probes. The provider gates admission
	// requests separately so playback retains a slot at any pool size.
	for range min(3, len(volumes)-1) {
		workers.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1))
				if i >= len(volumes) {
					return
				}
				if err := probe(i); err != nil {
					cancel(err)
					return
				}
			}
		})
	}
	workers.Wait()
	if err := context.Cause(ctx); err != nil {
		return record{}, nil, err
	}
	if remaining.Load() != 0 {
		return record{}, nil, reject(reasonArchiveSpan, ErrUnsupported)
	}
	if verifyMP4 {
		if err := verifyPlainVideo(media.Name, media.Size, ends); err != nil {
			return record{}, nil, err
		}
	}
	return media, memberKey, nil
}
