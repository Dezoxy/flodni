package warmer

import (
	"context"
	"testing"
	"time"
)

func TestColdPolicyReleasesCancelledPacksPacing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ft := &fakeTarget{}
	fed, finish := make(chan struct{}), make(chan struct{})
	ft.autoDone(func(_ *fakeTarget, hash string) {
		if hash == "pack" {
			close(fed)
		}
	})
	fd, stop := newFeeder(ft, 6)
	defer close(stop)
	fd.WarmContext = func(hash string) context.Context {
		if hash == "pack" {
			return ctx
		}
		return context.Background()
	}
	go func() {
		defer close(finish)
		fd.Pass([]Candidate{{"pack", fl(5228)}, {"unrelated", fl(1)}})
	}()
	select {
	case <-fed:
	case <-time.After(time.Second):
		t.Fatal("pack was not fed")
	}
	cancel()
	select {
	case <-finish:
	case <-time.After(time.Second):
		t.Fatal("canceled pack's pacing delayed the unrelated release")
	}
	if got := ft.hashes(); len(got) != 2 || got[1] != "unrelated" {
		t.Fatalf("feeds = %v", got)
	}
}
