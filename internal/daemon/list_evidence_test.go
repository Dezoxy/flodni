package daemon

import (
	"testing"
	"time"

	"flodni/internal/library"
)

func TestListEvidence(t *testing.T) {
	x := warmIndex(t)
	key := fk("abcd", 2)
	x.RecordWarm(warmUpdate{key: key, readability: readWarmed, deliveredAt: wt0.Add(-24 * time.Hour)})
	old := library.ListEvidence{Readability: "warmed", ReadAge: "older"}
	if got := x.listEvidence(key, 99, 0, false, false); got != old {
		t.Fatalf("historical record without indexed bytes = %+v", got)
	}
	if got := x.listEvidence(fk("abcd", 1), 99, 0, false, false); got != (library.ListEvidence{}) {
		t.Fatalf("another episode inherited evidence: %+v", got)
	}
	if got := x.listEvidence(key, 99, 100, true, true); got != (library.ListEvidence{Windows: "size_mismatch"}) {
		t.Fatalf("conflicting sizes: %+v", got)
	}
	old.Windows = "complete"
	if got := x.listEvidence(key, 99, 99, true, true); got != old {
		t.Fatalf("current index and historical delivery = %+v", got)
	}
	x.RecordWarm(warmUpdate{key: key, readability: readFailed, attemptAt: wt0.Add(-24*time.Hour + time.Second)})
	if got := x.listEvidence(key, 99, 99, true, false); got != (library.ListEvidence{Windows: "partial", Readability: "failed", ReadAge: "under_day"}) {
		t.Fatalf("partial with failed attempt: %+v", got)
	}
	x.RecordWarm(warmUpdate{key: key, readability: readPresent})
	if got := x.listEvidence(key, 99, 0, false, false); got != (library.ListEvidence{Readability: "present"}) {
		t.Fatalf("present reused prior attempt or delivery: %+v", got)
	}
	x.RecordWarm(warmUpdate{key: key, readability: readWarmed, deliveredAt: wt0.Add(time.Hour)})
	if got := x.listEvidence(key, 99, 0, false, false); got != (library.ListEvidence{Readability: "warmed"}) {
		t.Fatalf("future time gave an age: %+v", got)
	}
	x.RecordWarm(warmUpdate{key: key, readability: "private"})
	if got := x.listEvidence(key, 99, 0, false, false); got != (library.ListEvidence{}) {
		t.Fatalf("unrecognized record: %+v", got)
	}
}
