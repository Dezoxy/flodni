package warmup

import (
	"bytes"
	"errors"
	"os"
	"testing"
)

func TestRollingCatchupFragmentedTailOnLinux(t *testing.T) {
	s := newSwarm(9 * tailPage).allArrive()
	d := fillEnv(t, s)
	FileSize, TailWarmupSize = tailPage, 9*tailPage
	allocatedBytes = diskBytes
	head := d.filePath(fillKey.Hash, fillKey.FileIdx)
	tail := d.tailPath(fillKey.Hash, fillKey.FileIdx)
	for _, page := range []int64{2, 4, 6, 8} {
		d.writeTail(fillKey.Hash, fillKey.FileIdx, s.data[page*tailPage:(page+1)*tailPage], page*tailPage, 9*tailPage)
		f, err := d.getHandle(tail)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.f.Sync(); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(tail, os.O_RDWR|os.O_SYNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	d.replaceHandle(tail, &cachedHandle{f: f})
	info, err := os.Stat(tail)
	if err != nil {
		t.Fatal(err)
	}
	baseline := quota - 6*tailPage - diskBytes(info)
	setTotal(d, baseline+d.TrackedBytes())

	fetch := TailFetch
	wrote := false
	TailFetch = func(hash string, id int, off int64, dst []byte) (int, error) {
		if !wrote && d.headSize(head) == tailPage {
			wrote = true
			d.writeTail("competing", 1, s.data[:3*tailPage], 0, 3*tailPage)
		}
		return fetch(hash, id, off, dst)
	}
	req := fillReq()
	req.FileSize, req.Trigger = 9*tailPage, TriggerCatchup
	res, err := d.FillWindows(req)
	if !errors.Is(err, ErrNoRoom) || res.Evicted != 0 || !wrote || d.TrackedBytes() > quota {
		t.Fatalf("fragmented tail fill: res=%+v err=%v tracked=%d", res, err, d.TrackedBytes())
	}

	actual := baseline
	for _, path := range []string{head, tail, d.tailPath("competing", 1)} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		actual += diskBytes(info)
	}
	if actual > quota || d.TrackedBytes() != actual {
		t.Fatalf("tracked=%d actual=%d quota=%d", d.TrackedBytes(), actual, quota)
	}
	buf := make([]byte, tailPage)
	if n, err := d.ReadTail(fillKey.Hash, fillKey.FileIdx, buf, 2*tailPage, 9*tailPage); err != nil || n != len(buf) ||
		!bytes.Equal(buf, s.data[2*tailPage:3*tailPage]) {
		t.Fatalf("fragmented tail lost a verified extent: n=%d err=%v", n, err)
	}
}
