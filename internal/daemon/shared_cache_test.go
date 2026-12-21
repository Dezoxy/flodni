package daemon

import (
	"math"
	"testing"

	"flodni/internal/warmup"
)

func TestSharedCacheRequiresVerifiedVolumeAndWorkingSpace(t *testing.T) {
	const gib = 1 << 30
	v := warmup.AllocationSnapshot{Enabled: true, Available: true, LimitBytes: 12 * gib}
	if !sharedCacheFits(v, 8*gib, 2*gib) {
		t.Fatal("configured shares should fit")
	}
	for _, shares := range [][2]int64{{8 * gib, 2*gib + 1}, {0, gib}, {gib, 0}, {math.MaxInt64, math.MaxInt64}} {
		if sharedCacheFits(v, shares[0], shares[1]) {
			t.Fatalf("accepted unsafe quotas %v", shares)
		}
	}
	v.Available = false
	if sharedCacheFits(v, 8*gib, 2*gib) {
		t.Fatal("accepted unavailable mount")
	}
	v.Enabled, v.Available = false, true
	if sharedCacheFits(v, 8*gib, 2*gib) {
		t.Fatal("accepted disabled guard")
	}
}

func TestSharedCacheBusyBetweenUsenetReads(t *testing.T) {
	setupDashboardPlayback(t)
	session := openUsenetSession("sample", 128)
	if !sharedCacheBusy() {
		t.Error("open Usenet handle did not block reclamation")
	}
	session.release()
	if sharedCacheBusy() {
		t.Error("released Usenet handle still blocks reclamation")
	}
}

func TestSharedCacheTransfers(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name               string
		loan, usedA, usedB int64
		idle               bool
		wantLoan           int64
		reclaim            bool
	}{
		{"unused", 0, 2000, 200, false, 0, false},
		{"near limit", 0, 2020, 200, false, 256, false},
		{"leave donor room", 0, 2048, 896, false, 64, false},
		{"both under pressure", 0, 2048, 1010, true, 0, false},
		{"borrower still growing", 256, 2300, 128, true, 512, false},
		{"startup above configured share", 0, 2700, 256, false, 704, false},
		{"startup second over by ten", 0, 2028, 1034, false, -10, false},
		{"startup first over by ten", 0, 2058, 1004, false, 10, false},
		{"startup exactly fits", 0, 2816, 256, false, 768, false},
		{"startup partial loan", 0, 3030, 0, false, 960, false},
		{"inventories exceed budget", 0, 2700, 500, true, 0, false},
		{"lender waiting for idle", 256, 2300, 768, false, 256, false},
		{"return room below base", 256, 2300, 768, true, 192, true},
		{"only return what was lent", 16, 2064, 1008, true, 0, true},
		{"return unused room first", 256, 2192, 768, true, 208, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := cacheShare{base: 2048 * mib, limit: (2048 + tc.loan) * mib, used: tc.usedA * mib}
			b := cacheShare{base: 1024 * mib, limit: (1024 - tc.loan) * mib, used: tc.usedB * mib}
			var calls int
			var reclaimed bool
			resize := func(side *cacheShare) func(int64, bool) bool {
				return func(limit int64, reclaim bool) bool {
					calls++
					if reclaim {
						if !tc.idle || limit < side.base || limit >= side.limit {
							t.Fatal("unsafe reclaim")
						}
						reclaimed = true
						side.used = min(side.used, limit)
					}
					side.limit = limit
					if a.limit+b.limit > a.base+b.base || limit < side.used && side.used <= side.base {
						t.Fatal("unsafe intermediate limits")
					}
					return true
				}
			}
			a.resize, b.resize = resize(&a), resize(&b)
			// Reverse the arguments too. A stable allocation should not
			// bounce back just because the scan order changed.
			for i := range 4 {
				if i%2 != 0 {
					balanceSharedCache(b, a, tc.idle)
				} else {
					balanceSharedCache(a, b, tc.idle)
				}
				if i == 0 && a.limit != a.base+tc.wantLoan*mib {
					t.Fatalf("first pass limit = %d MiB, want %d", a.limit/mib, a.base/mib+tc.wantLoan)
				}
			}
			if a.limit != a.base+tc.wantLoan*mib || b.limit != b.base-tc.wantLoan*mib || reclaimed != tc.reclaim || calls > 2 {
				t.Fatalf("limits = %d, %d MiB, reclaim = %v, calls = %d", a.limit/mib, b.limit/mib, reclaimed, calls)
			}
		})
	}
}

func TestSharedCacheRefusedTransfer(t *testing.T) {
	const gib = 1 << 30
	a := cacheShare{base: gib, limit: gib, used: gib}
	b := cacheShare{base: gib, limit: gib}
	a.resize = func(int64, bool) bool { t.Fatal("expansion before donor committed"); return false }
	b.resize = func(int64, bool) bool { return false }
	balanceSharedCache(a, b, true)

	b.resize = func(n int64, _ bool) bool { b.limit = n; return true }
	a.resize = func(int64, bool) bool { return false }
	balanceSharedCache(a, b, true)
	if b.limit != gib-sharedCacheChunk || a.limit != gib {
		t.Fatalf("expected unallocated capacity after refused expansion")
	}
	a.resize = func(n int64, _ bool) bool { a.limit = n; return true }
	balanceSharedCache(a, b, true)
	if b.limit != gib-sharedCacheChunk || a.limit != gib+sharedCacheChunk {
		t.Fatal("failed to restore unallocated capacity")
	}
}

func TestSharedCacheWindowHeadroom(t *testing.T) {
	const mib = 1 << 20
	const base = 1024 * mib
	for _, tc := range []struct {
		name            string
		head, tail, low int64
	}{
		{"small", 4 * mib, 4 * mib, 32 * mib},
		{"defaults", 64 * mib, 16 * mib, 80*mib + 4096},
		{"large head", 128 * mib, 16 * mib, 144*mib + 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			torrent := cacheShare{base: base, limit: base, window: torrentWindowBytes(tc.head, tc.tail, base)}
			usenet := cacheShare{base: base, limit: base}
			torrent.resize = func(n int64, reclaim bool) bool {
				if reclaim {
					t.Fatal("unexpected torrent reclaim")
				}
				torrent.limit = n
				return true
			}
			usenet.resize = func(n int64, reclaim bool) bool {
				if reclaim {
					usenet.used = min(usenet.used, n)
				}
				usenet.limit = n
				return true
			}
			// Repeated borrowing from an empty torrent cache must still
			// allow the next whole pair, including the aligned tail.
			want := tc.low + 32*mib
			for range 6 {
				usenet.used = usenet.limit
				balanceSharedCache(torrent, usenet, true)
			}
			if torrent.limit != want {
				t.Fatalf("donor floor = %d, want %d", torrent.limit, want)
			}
			// Fill part of the retained space. A loan must be returned
			// while more than 32 MiB is still free for larger windows.
			torrent.used = 32 * mib
			balanceSharedCache(usenet, torrent, true)
			if torrent.limit-torrent.used != want {
				t.Fatal("lender failed to recover headroom")
			}
			balanceSharedCache(torrent, usenet, true)
			if torrent.limit-torrent.used != want {
				t.Fatal("headroom bounced after reclaim")
			}

			torrent.limit, torrent.used = base, 0
			usenet.limit, usenet.used = base, 2*base-64*mib
			balanceSharedCache(torrent, usenet, false)
			if torrent.limit != want {
				t.Fatal("restart ignored the minimum usable quota")
			}

			torrent.limit, torrent.used = base, 128*mib
			usenet.limit, usenet.used = base, 2*base-torrent.used
			balanceSharedCache(torrent, usenet, false)
			if torrent.limit-torrent.used != torrent.window {
				t.Fatal("restart lent space for a complete window from an occupied donor")
			}

			torrent.limit, torrent.used = base, base-tc.low
			usenet.limit, usenet.used = base, 0
			balanceSharedCache(torrent, usenet, true)
			if torrent.limit != base+sharedCacheChunk {
				t.Fatal("torrent pressure failed to trigger a loan")
			}
		})
	}
}
