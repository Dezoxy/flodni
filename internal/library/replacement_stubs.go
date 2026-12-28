package library

import (
	"bytes"
	"errors"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Only unescaped, unreserved components may precede the stream endpoint.
var replacementStreamPath = regexp.MustCompile(`^/[A-Za-z0-9._~/-]+$`)

// Never make a rollback copy of a legacy URL with credentials, custom
// parameters, or a tracker-bearing magnet.
func safeBackup(data []byte, streamBase string) bool {
	st, raw, err := parseStubURL(data)
	if err != nil {
		return false
	}
	u, err := url.Parse(raw)
	endpoint, _, _ := strings.Cut(raw, "?")
	if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		strings.ContainsAny(raw, "#%\\") || !replacementStreamPath.MatchString(u.Path) || path.Clean(u.Path) != u.Path ||
		(u.Path != "/stream" && endpoint != streamBase+"/stream") {
		return false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || strings.ContainsAny(u.RawQuery, "%+") || !reHex40.MatchString(st.Hash) ||
		!strings.EqualFold(query.Get("link"), st.Hash) || st.FileIndex <= 0 || query.Get("index") != strconv.Itoa(st.FileIndex) {
		return false
	}
	for k, values := range query {
		if len(values) != 1 || (k != "index" && k != "link" && (k != "play" || values[0] != "")) {
			return false
		}
	}
	encoded, err := encodeStub(raw, st.Size, st.Hash, "")
	if err == nil && bytes.Equal(data, encoded) {
		return true
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	return len(lines) >= 2 && lines[0] == raw && lines[1] == strconv.FormatInt(st.Size, 10) &&
		(len(lines) == 2 || len(lines) == 3 && lines[2] == "magnet:?xt=urn:btih:"+st.Hash)
}

func (r *ReplacementRecovery) stage(tv *os.Root, in *replacementIntent, i int, p replacementPlan, e replacementEntry, streamBase string) (replacementEntry, error) {
	parent, id, err := openSeason(tv, r.tv, p.file.Path, true)
	if err != nil {
		return e, err
	}
	defer func() { _ = parent.Close() }()
	e.Parent = id
	current, data, err := evidenceAt(parent, filepath.Base(p.file.Path))
	if err != nil || !bytes.Equal(data, p.before) {
		return e, errOwnership
	}
	e.Before, e.After = current, current
	if e.distinct() && !rowOnlyPrior(r.tv, p.update.Before.FilePath) {
		oldPath := p.update.Before.FilePath
		old, id, err := openSeason(tv, r.tv, oldPath, false)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return e, err
		}
		if old != nil {
			defer func() { _ = old.Close() }()
			e.OldParent = id
			e.Old, _, err = evidenceAt(old, filepath.Base(oldPath))
			if err != nil {
				return e, err
			}
		}
	}
	if bytes.Equal(data, p.after) {
		return e, nil
	}
	if data != nil && !safeBackup(data, streamBase) || !safeBackup(p.after, streamBase) {
		return e, errOwnership
	}
	write := func(backup bool, data []byte) (stubEvidence, error) {
		name := in.temp(i, backup)
		if err := r.writePrivate(parent, name, data, "stage-sync"); err != nil {
			return stubEvidence{}, err
		}
		proof, _, err := evidenceAt(parent, name)
		if err != nil || proof.Digest != digestOf(data) {
			return stubEvidence{}, errOwnership
		}
		return proof, nil
	}
	if data != nil {
		e.Backup, err = write(true, data)
		if err != nil {
			return e, err
		}
		e.Backup.Mode = e.Before.Mode
	}
	e.After, err = write(false, p.after)
	if err != nil {
		return e, err
	}
	e.After.Mode = 0644
	if e.After.Hash != in.Hash || e.After.Index != p.file.FileIndex || e.After.Size != p.file.Size {
		return e, errOwnership
	}
	return e, syncRoot(parent)
}

// No journal was published. Only remove the exact stages just created,
// never a directory scan or a file found by name alone.
func (r *ReplacementRecovery) discardStages(tv *os.Root, in *replacementIntent) {
	for i, e := range in.Entries {
		parent, id, err := openSeason(tv, r.tv, e.Update.After.FilePath, false)
		if err != nil {
			continue
		}
		if id == e.Parent {
			for _, backup := range []bool{false, true} {
				expected := e.After
				if backup {
					expected = e.Backup
				}
				name := in.temp(i, backup)
				if found, err := checkStage(parent, name, expected); err == nil && found {
					_ = parent.Remove(name)
				}
			}
		}
		_ = parent.Close()
	}
}

func checkStage(parent *os.Root, name string, expected stubEvidence) (bool, error) {
	proof, _, err := evidenceAt(parent, name)
	if err != nil || proof.Hash == "" {
		return false, err
	}
	if proof.Mode == 0600 {
		proof.Mode = expected.Mode
	}
	if proof != expected {
		return false, errOwnership
	}
	return true, nil
}

type visitMode int

const (
	checkStub visitMode = iota
	checkStaged
	publishStub
	checkPublished
	recoverStub
	checkFinished
)

func (r *ReplacementRecovery) checkAll(tv *os.Root, in *replacementIntent, committed bool, mode visitMode) error {
	if fi, err := os.Lstat(r.tv); err != nil || !fi.IsDir() || identityOf(fi) != in.Root {
		return errOwnership
	}
	if err := r.checkCompetingClaims(tv, in); err != nil {
		return err
	}
	for i := range in.Entries {
		if err := r.visit(tv, in, i, committed, mode, nil); err != nil {
			return err
		}
	}
	return nil
}

// Exact file_path queries miss alternate spellings and directory links.
// Include each parent/name pair so a second claim on an absent destination
// is caught before publication. Stat only through the already pinned TV root.
func (r *ReplacementRecovery) checkCompetingClaims(tv *os.Root, in *replacementIntent) error {
	type slot struct {
		parent fileID
		name   string
	}
	keys := make(map[string]bool)
	paths := make(map[string]bool)
	names := make(map[string]bool)
	slots := make(map[slot]bool)
	files := make(map[fileID]bool)
	add := func(path string, parent fileID) {
		name := strings.ToLower(filepath.Base(path))
		names[name] = true
		paths[strings.ToLower(path)] = true
		slots[slot{parent, name}] = true
	}
	for _, e := range in.Entries {
		keys[e.Update.After.EpisodeKey] = true
		add(e.Update.After.FilePath, e.Parent)
		if e.distinct() && e.Update.Before.FilePath != "" {
			add(e.Update.Before.FilePath, e.OldParent)
		}
		for _, proof := range []stubEvidence{e.Before, e.After, e.Backup, e.Old} {
			if proof.ID.Inode != 0 {
				files[proof.ID] = true
			}
		}
	}
	return r.db.VisitEpisodePaths(func(key, path string) error {
		// checkRow requires this key's exact expected row.
		if keys[key] {
			return nil
		}
		// Generated paths never contain parent traversal. Rel and Clean
		// collapse it before resolving directory links, even when a
		// noncanonical root prefix hides an alias to an owned file.
		for part := range strings.SplitSeq(path, string(filepath.Separator)) {
			if part == ".." {
				return errOwnership
			}
		}
		if paths[strings.ToLower(filepath.Clean(path))] {
			return errOwnership
		}
		name := strings.ToLower(filepath.Base(path))
		rel, err := localMediaPath(r.tv, path)
		if err != nil {
			if names[name] {
				return errOwnership
			}
			return nil
		}
		fi, err := tv.Stat(rel)
		if err == nil {
			if files[identityOf(fi)] {
				return errOwnership
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return errOwnership
		}
		// A dangling leaf can become a claim on a new stub as soon as
		// it is published, even when the link has a different basename.
		if _, err := tv.Lstat(rel); !errors.Is(err, os.ErrNotExist) {
			return errOwnership
		}
		if names[name] {
			dir, _ := filepath.Split(rel)
			parent, err := tv.Stat(dir)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return errOwnership
			}
			if err == nil && slots[slot{identityOf(parent), name}] {
				return errOwnership
			}
		}
		return nil
	})
}

func (r *ReplacementRecovery) checkRow(e replacementEntry, committed bool) error {
	expected := e.Update.Before
	if committed {
		expected = &e.Update.After
	}
	key := e.Update.After.EpisodeKey
	row, ok, err := r.db.GetEpisode(key)
	if err != nil || ok != (expected != nil) || ok && *row != *expected {
		return errOwnership
	}
	paths := []string{e.Update.After.FilePath}
	if e.distinct() && e.Update.Before.FilePath != "" {
		paths = append(paths, e.Update.Before.FilePath)
	}
	for _, path := range paths {
		entries, err := r.db.EpisodesByFilePath(path)
		if err != nil {
			return err
		}
		for _, row := range entries {
			if expected == nil || row != *expected {
				return errOwnership
			}
		}
	}
	return nil
}

// Validate every sibling before starting recovery, then repeat the checks
// while holding the actual parent handles used for each rename or unlink.
func (r *ReplacementRecovery) visit(tv *os.Root, in *replacementIntent, i int, committed bool, mode visitMode, oldRemoved func(int)) error {
	e := in.Entries[i]
	if err := r.checkRow(e, committed); err != nil {
		return err
	}
	dest := e.Update.After.FilePath
	parent, id, err := openSeason(tv, r.tv, dest, false)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if id != e.Parent {
		return errOwnership
	}
	name := filepath.Base(dest)
	current, _, err := evidenceAt(parent, name)
	if err != nil {
		return err
	}
	stage, backup := in.temp(i, false), in.temp(i, true)
	staged, err := checkStage(parent, stage, e.After)
	if err != nil {
		return err
	}
	saved, err := checkStage(parent, backup, e.Backup)
	if err != nil {
		return err
	}
	if mode == checkStaged && (current != e.Before || staged != (e.Before != e.After) || saved != (e.Backup.Hash != "")) {
		return errOwnership
	}
	if mode == checkFinished && (staged || saved || !committed && current != e.Before && (e.Backup.Hash == "" || current != e.Backup)) {
		return errOwnership
	}
	switch {
	case committed || mode == checkPublished:
		if current != e.After || staged || !committed && (e.Backup.Hash != "") != saved {
			return errOwnership
		}
	case current == e.Before:
		if mode == publishStub && (!staged || saved != (e.Backup.Hash != "")) {
			return errOwnership
		}
	case current == e.After:
		if mode == publishStub || staged || saved != (e.Backup.Hash != "") {
			return errOwnership
		}
	case e.Backup.Hash != "" && current == e.Backup:
		if mode == publishStub || staged || saved {
			return errOwnership
		}
	default:
		return errOwnership
	}
	if e.distinct() && !rowOnlyPrior(r.tv, e.Update.Before.FilePath) {
		path := e.Update.Before.FilePath
		old, id, err := openSeason(tv, r.tv, path, false)
		if errors.Is(err, os.ErrNotExist) && e.OldParent == (fileID{}) && e.Old == (stubEvidence{}) {
			// A stale registry row can outlive its whole season directory.
			// Its absence was recorded. No operation on this path is allowed.
		} else if err != nil {
			return err
		} else {
			defer func() { _ = old.Close() }()
			actual, _, err := evidenceAt(old, filepath.Base(path))
			if err != nil || id != e.OldParent || (actual != e.Old && !(committed && actual.Hash == "")) {
				return errOwnership
			}
			if mode == checkFinished && committed && actual.Hash != "" {
				return errOwnership
			}
			if mode == recoverStub && committed {
				if actual.Hash != "" {
					if err := old.Remove(filepath.Base(path)); err != nil {
						return err
					}
					if oldRemoved != nil {
						oldRemoved(i)
					}
				}
				if err := syncRoot(old); err != nil {
					return err
				}
			}
		}
	}
	switch mode {
	case publishStub:
		if err := renameStage(parent, stage, name, e.After); err != nil {
			return err
		}
		return errors.Join(r.boundary("stub-sync"), syncRoot(parent))
	case recoverStub:
		if !committed && current == e.After && e.Before != e.After {
			if saved {
				if err := renameStage(parent, backup, name, e.Backup); err != nil {
					return err
				}
				saved = false
			} else if err := parent.Remove(name); err != nil {
				return err
			}
		}
		if saved {
			if err := parent.Remove(backup); err != nil {
				return err
			}
		}
		if staged {
			if err := parent.Remove(stage); err != nil {
				return err
			}
		}
		return syncRoot(parent)
	}
	return nil
}
