package warmer

import (
	"testing"

	"flodni/internal/warmup"
)

func TestProtectSharedCache(t *testing.T) {
	k := warmup.FileKey{Hash: "a", FileIdx: 1}
	w := &Warmer{protected: make(map[warmup.FileKey]int)}
	if !w.ProtectSharedCache(k) {
		t.Fatal("missing policy did not protect cache")
	}
	enabled, played := true, false
	w.d.Policy = func() warmup.EvictPolicy { return warmup.EvictNeverPlayed }
	w.d.CatchupEvictNeverPlayed = func() bool { return enabled }
	if !w.ProtectSharedCache(k) {
		t.Fatal("missing history did not protect cache")
	}
	w.d.CatchupEverPlayed = func(warmup.FileKey) bool { return played }
	if w.ProtectSharedCache(k) {
		t.Fatal("idle never-played window should be eligible")
	}
	j := &job{all: []warmup.FileKey{k}}
	w.setProtected(j, 1)
	if !w.ProtectSharedCache(k) {
		t.Fatal("active fill unprotected")
	}
	w.setProtected(j, -1)
	played = true
	if !w.ProtectSharedCache(k) {
		t.Fatal("play history ignored")
	}
	enabled, played = false, false
	if !w.ProtectSharedCache(k) {
		t.Fatal("eviction opt-out ignored")
	}
}
