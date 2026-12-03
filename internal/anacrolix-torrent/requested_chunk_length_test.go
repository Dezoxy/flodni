package torrent

import (
	"testing"

	pp "github.com/anacrolix/torrent/peer_protocol"
)

// Request lengths are chosen by the peer and become keys of a process-wide map, so only powers of
// two get a key of their own (engine hardening, adapted from upstream 7d5586d).
func TestRequestedChunkLengthKey(t *testing.T) {
	for _, tc := range []struct {
		length pp.Integer
		want   string
	}{
		{0, "other"},
		{1, "1"},
		{2, "2"},
		{3, "other"},
		{16384, "16384"},
		{16385, "other"},
		{16383, "other"},
		{1 << 30, "1073741824"},
		{1 << 31, "2147483648"},
		{1<<31 + 1, "other"},
		{1<<32 - 1, "other"},
	} {
		if got := requestedChunkLengthKey(tc.length); got != tc.want {
			t.Errorf("length %d: key %q, want %q", tc.length, got, tc.want)
		}
	}
}
