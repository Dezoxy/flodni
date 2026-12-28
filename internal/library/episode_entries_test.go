package library

import (
	"errors"
	"slices"
	"testing"
)

func TestEpisodeEntryNotifications(t *testing.T) {
	for _, tc := range []struct {
		name, fail string
		ordinary   bool
		published  int
		oldRemoved bool
	}{
		{"mixed replacement", "", false, 3, true},
		{"ordinary replacement", "", true, 3, true},
		{"before publish", "prepared", false, 0, false},
		{"after rename", "stub-sync", false, 1, false},
		{"partial rollback", "stub-1", false, 2, false},
		{"cleanup paused after unlink", "cleanup-1", false, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, req := setupReplacement(t, t.TempDir())
			if tc.ordinary {
				m.cfg.Replacements = nil
			} else if tc.fail != "" {
				m.cfg.Replacements.step = func(step string) error {
					if step == tc.fail {
						return errors.New("stop")
					}
					return nil
				}
			}
			var paths []string
			// E01 reuses its name. E02 changes names. E03 is a fresh publication.
			for ep := 1; ep <= tc.published; ep++ {
				one := req
				one.Episode = ep
				paths = append(paths, m.singleEpisodePath(one, one.Hash))
			}
			if tc.oldRemoved {
				old := req
				old.Episode = 2
				paths = append(paths, m.singleEpisodePath(old, oldHash))
			}
			begun := false
			m.cfg.BeginAdd = func() func() { begun = true; return func() { begun = false } }
			var got []string
			m.cfg.NotifyEpisodeEntries = func(batch []string) {
				if begun || got != nil || len(batch) == 0 {
					t.Fatal("early, repeated or empty notification")
				}
				for _, locks := range []*keyLocks{m.hashLocks, m.showLocks, m.removalLocks} {
					locks.mu.Lock()
					n := len(locks.locks)
					locks.mu.Unlock()
					if n != 0 {
						t.Fatal("add still holds a keyed lock")
					}
				}
				if r := m.cfg.Replacements; r != nil {
					if !r.mu.TryLock() {
						t.Fatal("replacement lock held during notification")
					}
					r.mu.Unlock()
				}
				got = slices.Clone(batch)
			}
			_, err := m.Add(t.Context(), req)
			if (err != nil) != (tc.fail != "") {
				t.Fatalf("Add error = %v", err)
			}
			slices.Sort(got)
			slices.Sort(paths)
			if !slices.Equal(got, paths) {
				t.Fatalf("notified %v, want %v", got, paths)
			}
		})
	}
}

func TestEpisodeEntryNotificationsSkipUnchanged(t *testing.T) {
	e, _, old, req := sharedEpisode(t)
	var got []string
	e.m.cfg.NotifyEpisodeEntries = func(paths []string) { got = append(got, paths...) }
	req.Episode = 1
	req.Replace = ReplaceNever
	if _, err := e.add(req); err != nil {
		t.Fatal(err)
	}
	req.Replace, req.DryRun = ReplaceAlways, true
	if _, err := e.add(req); err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatal("refusal or preview notified a name")
	}
	req.DryRun = false
	for range 2 {
		if _, err := e.add(req); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(got, []string{old.Path}) {
		t.Fatalf("expected one publication, got %v", got)
	}
	if _, err := e.m.Remove(t.Context(), RemoveRequest{Path: old.Path}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatal("removal can run within FUSE and must not notify")
	}
}
