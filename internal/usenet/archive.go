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

func (l *Library) probeArchive(parent context.Context, volumes []record) (record, error) {
	if len(volumes) < 2 || len(volumes) > maxVolumes {
		return record{}, ErrUnsupported
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	media := record{Spans: make([]span, len(volumes))}
	var version int
	var remaining atomic.Int64
	probe := func(i int) error {
		v := &volumes[i]
		first, last, err := l.probe(ctx, v)
		if err != nil {
			return err
		}
		m, err := parseRARVolume(first, last, i, len(volumes))
		if err != nil {
			return err
		}
		s := span{Size: v.Size, Stride: v.Stride, IDs: v.IDs, Offset: m.offset, Length: m.length}
		if !s.validSize() || s.Offset == 0 {
			return ErrUnsupported
		}
		if i == 0 {
			name, err := checkVideoName(m.name)
			if err != nil || name == "" || (m.version != 4 && m.version != 5) || s.Offset >= int64(len(first.Data)) {
				return ErrUnsupported
			}
			end := min(int64(len(first.Data)), s.Offset+s.Length)
			if !videoMagic(name, first.Data[s.Offset:end]) {
				return ErrUnsupported
			}
			media.Name, media.Size = name, m.size
			version = m.version
			remaining.Store(m.size)
		}
		if m.name != media.Name || m.version != version || m.size != media.Size || m.size <= 0 {
			return ErrUnsupported
		}
		if remaining.Add(-s.Length) < 0 {
			return ErrUnsupported
		}
		media.Spans[i] = s
		return nil
	}

	// Establish the member identity and signature before spending any other
	// connections. The remaining probes write disjoint slots in volume order.
	if err := probe(0); err != nil {
		return record{}, err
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
		return record{}, err
	}
	if remaining.Load() != 0 {
		return record{}, ErrUnsupported
	}
	return media, nil
}
