package warmup

import (
	"bytes"
	"testing"
)

// BenchmarkReadCheckedMiss excludes memo reuse, but the filesystem page
// cache may be warm. Throughput counts only bytes returned to the caller.
func BenchmarkReadCheckedMiss(b *testing.B) {
	const request = 128 << 10
	x := newCheckFixture(b, 2*checkBlockSize, false)
	data := newSwarm(x.size).data
	x.write(b, 0, data)
	for _, tc := range []struct {
		name   string
		off    int64
		blocks uint64
	}{
		{"one", 0, 1},
		{"crossing", checkBlockSize - request/2, 2},
	} {
		b.Run(tc.name, func(b *testing.B) {
			dst := make([]byte, request)
			want := data[tc.off : tc.off+request]
			memo := &x.d.checked
			before := memo.next.Load()
			b.ReportAllocs()
			b.SetBytes(request)
			for b.Loop() {
				n, origins, err := x.d.ReadChecked(b.Context(), x.key, x.size, tc.off, dst, nil)
				b.StopTimer()
				if err != nil || n != request || origins != (CheckedOrigins{Head: request}) || !bytes.Equal(dst, want) {
					b.Fatalf("checked read returned %d bytes, origins %+v, error %v", n, origins, err)
				}
				after := memo.next.Load()
				if after-before != tc.blocks {
					b.Fatalf("loaded %d new blocks, want %d", after-before, tc.blocks)
				}
				before = after
				for i := range memo.entries {
					memo.entries[i].Store(nil)
				}
				clear(dst)
				b.StartTimer()
			}
		})
	}
}
