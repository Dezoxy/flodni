package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"flodni/internal/atomicfile"
)

const (
	subtitleJournalLimit = 32 << 20
	subtitleItemLimit    = 250_000
)

type subtitleJournalHeader struct {
	Version      int    `json:"version"`
	Hide         bool   `json:"hide"`
	Scope        string `json:"scope"`
	Server       string `json:"server"`
	Unconfirmed  int    `json:"unconfirmed,omitempty"`
	BackoffUntil int64  `json:"backoff_until,omitempty"`
}

type subtitleJournalEvent struct {
	Key      int64 `json:"key,omitempty"`
	At       int64 `json:"at,omitempty"`
	Prior    bool  `json:"prior,omitempty"`
	Fallback bool  `json:"fallback,omitempty"`
	subtitleEvidence
}

type subtitleEvidence struct {
	State    string `json:"state"`
	Baseline int    `json:"baseline,omitempty"`
	Media    string `json:"media,omitempty"`
	Scope    string `json:"scope,omitempty"`
}

type subtitleMediaKey struct {
	key   int64
	media string
}

const (
	subtitleIntent      = "intent"
	subtitleSubmitted   = "submitted"
	subtitleVerified    = "verified"
	subtitleUnconfirmed = "unconfirmed"
	subtitleAmbiguous   = "ambiguous"
	subtitleAbsent      = "no_embedded_tracks"
	subtitleFallback    = "accepted_fallback"
	subtitleNoStreams   = "missing_stream_details"
	subtitleFailed      = "failed"
	subtitleDeferred    = "deferred"
	subtitleComplete    = "complete"
)

type subtitleJournal struct {
	path            string
	header          subtitleJournalHeader
	done            map[subtitleMediaKey]subtitleEvidence
	prior           map[subtitleMediaKey]subtitleEvidence
	pending         int64
	pendingAccepted bool
	pendingFallback bool
	pendingEvidence subtitleEvidence
	complete        bool
	bytes           int
}

// subtitleJournalLock prevents two daemon processes from queueing the same
// library while they share this STATE directory.
func subtitleJournalLock(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func loadSubtitleJournal(path string) (*subtitleJournal, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, subtitleJournalLimit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > subtitleJournalLimit {
		return nil, errors.New("Plex subtitle journal exceeds its limit")
	}
	lastLine := bytes.LastIndexByte(data, '\n') + 1
	line, rest, ok := bytes.Cut(data[:lastLine], []byte{'\n'})
	j := &subtitleJournal{path: path, done: make(map[subtitleMediaKey]subtitleEvidence), prior: make(map[subtitleMediaKey]subtitleEvidence), bytes: lastLine}
	if !ok || json.Unmarshal(line, &j.header) != nil || j.header.Version != 1 {
		return nil, errors.New("invalid Plex subtitle journal header")
	}
	for len(rest) > 0 {
		line, rest, _ = bytes.Cut(rest, []byte{'\n'})
		var e subtitleJournalEvent
		if len(line) > 1024 || json.Unmarshal(line, &e) != nil || !j.apply(e) || max(len(j.done), len(j.prior)) > subtitleItemLimit {
			return nil, errors.New("invalid Plex subtitle journal event")
		}
	}
	// A crash can tear the last append. Previously fsynced lines remain valid.
	if lastLine < len(data) {
		if err := atomicfile.WriteFile(path, data[:lastLine], 0600); err != nil {
			return nil, err
		}
	}
	return j, nil
}

func (j *subtitleJournal) apply(e subtitleJournalEvent) bool {
	if j.complete || e.Key < 0 || (e.State == subtitleComplete) != (e.Key == 0) {
		return false
	}
	if e.Prior {
		if e.Key == 0 || !subtitleTerminalEvidence(e.State) {
			return false
		}
		j.prior[subtitleMediaKey{e.Key, e.Media}] = e.subtitleEvidence
		return true
	}
	switch e.State {
	case subtitleIntent:
		if j.pending != 0 {
			return false
		}
		j.pending = e.Key
		j.pendingEvidence, j.pendingFallback = e.subtitleEvidence, e.Fallback
	case subtitleSubmitted:
		if j.pending != e.Key || j.pendingAccepted {
			return false
		}
		j.pendingAccepted = true
	case subtitleVerified, subtitleUnconfirmed, subtitleAmbiguous, subtitleAbsent, subtitleFallback, subtitleNoStreams, subtitleFailed, subtitleDeferred:
		if j.pending != 0 && j.pending != e.Key {
			return false
		}
		if e.State == subtitleDeferred {
			if j.pending != e.Key || j.pendingAccepted {
				return false
			}
		} else {
			j.done[subtitleMediaKey{e.Key, e.Media}] = e.subtitleEvidence
		}
		j.pending, j.pendingAccepted, j.pendingFallback = 0, false, false
		j.pendingEvidence = subtitleEvidence{}
		j.noteConvergence(e)
	case subtitleComplete:
		if j.pending != 0 {
			return false
		}
		j.complete = true
	default:
		return false
	}
	return true
}

func subtitleTerminalEvidence(state string) bool {
	switch state {
	case subtitleVerified, subtitleUnconfirmed, subtitleAmbiguous, subtitleAbsent, subtitleFallback, subtitleNoStreams, subtitleFailed:
		return true
	}
	return false
}

func (j *subtitleJournal) noteConvergence(e subtitleJournalEvent) {
	if e.At == 0 { // a compacted outcome or an item already restored before Analyze
		return
	}
	switch e.State {
	case subtitleVerified:
		j.header.Unconfirmed, j.header.BackoffUntil = 0, 0
	case subtitleUnconfirmed, subtitleAmbiguous:
		j.header.Unconfirmed++
		if j.header.Unconfirmed >= subtitleBackoffAfter {
			j.header.Unconfirmed = 0
			j.header.BackoffUntil = time.Unix(e.At, 0).Add(subtitleBackoff).Unix()
		}
	}
}

func (j *subtitleJournal) rewrite() error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	if err := enc.Encode(j.header); err != nil {
		return err
	}
	for identity, evidence := range j.prior {
		if err := enc.Encode(subtitleJournalEvent{Key: identity.key, Prior: true, subtitleEvidence: evidence}); err != nil {
			return err
		}
	}
	for identity, evidence := range j.done {
		if err := enc.Encode(subtitleJournalEvent{Key: identity.key, subtitleEvidence: evidence}); err != nil {
			return err
		}
	}
	if j.pending != 0 {
		if err := enc.Encode(subtitleJournalEvent{Key: j.pending, Fallback: j.pendingFallback, subtitleEvidence: j.pendingEvidence}); err != nil {
			return err
		}
		if j.pendingAccepted {
			if err := enc.Encode(subtitleJournalEvent{Key: j.pending, subtitleEvidence: subtitleEvidence{State: subtitleSubmitted}}); err != nil {
				return err
			}
		}
	}
	if b.Len() > subtitleJournalLimit {
		return errors.New("Plex subtitle journal exceeds its limit")
	}
	if err := atomicfile.WriteFile(j.path, b.Bytes(), 0600); err != nil {
		return err
	}
	j.bytes = b.Len()
	return nil
}

func (j *subtitleJournal) record(key int64, status string) error {
	e := subtitleEvidence{}
	if key != 0 && key == j.pending {
		e = j.pendingEvidence
	}
	e.State = status
	return j.recordEvidence(key, e)
}

func (j *subtitleJournal) recordEvidence(key int64, e subtitleEvidence) error {
	if e.State == subtitleFailed || e.State == subtitleNoStreams {
		e.Scope = j.header.Scope
	}
	return j.append(subtitleJournalEvent{Key: key, At: time.Now().Unix(), subtitleEvidence: e})
}

func (j *subtitleJournal) append(e subtitleJournalEvent) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if j.bytes+len(data)+1 > subtitleJournalLimit || (e.Key > 0 && len(j.done) >= subtitleItemLimit) {
		return errors.New("Plex subtitle journal reached its limit")
	}
	f, err := os.OpenFile(j.path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(data, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if !j.apply(e) {
		return errors.New("invalid Plex subtitle journal update")
	}
	j.bytes += len(data) + 1
	return nil
}
