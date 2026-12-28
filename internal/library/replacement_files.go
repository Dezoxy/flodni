package library

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"flodni/internal/vfs"
)

const (
	journalName            = "tv-replacement.json"
	maxJournalBytes        = 32 << 20
	maxReplacementEpisodes = 10000
)

var errOwnership = errors.New("TV replacement ownership cannot be verified")

type fileID struct {
	Device uint64
	Inode  uint64
}

func identityOf(fi os.FileInfo) fileID {
	st := fi.Sys().(*syscall.Stat_t)
	return fileID{uint64(st.Dev), uint64(st.Ino)}
}

func digestOf(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// Bind a journal to its original directory and inode. Copying an otherwise
// identical file onto another volume must not turn it into unlink authority.
func journalDigest(state *os.Root, data []byte) (string, error) {
	dir, err := state.Stat(".")
	if err != nil {
		return "", err
	}
	file, err := state.Lstat(journalName)
	if err != nil {
		return "", err
	}
	return digestOf([]byte(fmt.Sprintf("%v/%v/%s", identityOf(dir), identityOf(file), digestOf(data)))), nil
}

// The exact bytes stay on disk. A fingerprint alone never authorizes a
// change: the file, its parent and its full stream identity must also match.
type stubEvidence struct {
	ID     fileID
	Mode   fs.FileMode
	Digest string
	Hash   string
	Index  int
	Size   int64
}

func evidenceAt(root *os.Root, name string) (stubEvidence, []byte, error) {
	data, fi, err := vfs.ReadStubBytesAt(root, name)
	if errors.Is(err, fs.ErrNotExist) {
		return stubEvidence{}, nil, nil
	}
	if err != nil {
		return stubEvidence{}, nil, err
	}
	st, err := parseStub(data)
	if err != nil || fi.Sys().(*syscall.Stat_t).Nlink != 1 || !matchesEpisodeStream(data, fi, name, st.Hash, FileStat{ID: st.FileIndex, Length: st.Size}) {
		return stubEvidence{}, nil, errOwnership
	}
	return stubEvidence{identityOf(fi), fi.Mode().Perm(), digestOf(data), st.Hash, st.FileIndex, st.Size}, data, nil
}

// Open each component relative to a pinned directory. Compare the handle
// against the lstat result so even a symlink confined to TV is refused.
func checkedRoot(path string) (*os.Root, fileID, error) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.IsDir() {
		return nil, fileID{}, errOwnership
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fileID{}, err
	}
	now, err := root.Stat(".")
	if err != nil || !os.SameFile(fi, now) {
		_ = root.Close()
		return nil, fileID{}, errOwnership
	}
	return root, identityOf(now), nil
}

func openSeason(root *os.Root, tv, path string, create bool) (*os.Root, fileID, error) {
	rel, err := localMediaPath(tv, path)
	parts := strings.Split(rel, string(filepath.Separator))
	if err != nil || filepath.Clean(path) != path || len(parts) != 3 || !fs.ValidPath(rel) || strings.Contains(rel, "\\") {
		return nil, fileID{}, errOwnership
	}
	parent := root
	defer func() {
		if parent != root {
			_ = parent.Close()
		}
	}()
	var id fileID
	for _, part := range parts[:2] {
		fi, err := parent.Lstat(part)
		if create && errors.Is(err, fs.ErrNotExist) {
			if err := parent.Mkdir(part, 0755); err != nil && !errors.Is(err, fs.ErrExist) {
				return nil, fileID{}, err
			}
			fi, err = parent.Lstat(part)
		}
		if !create && errors.Is(err, fs.ErrNotExist) {
			return nil, fileID{}, fs.ErrNotExist
		}
		if err != nil || !fi.IsDir() {
			return nil, fileID{}, errOwnership
		}
		next, err := parent.OpenRoot(part)
		if err != nil {
			return nil, fileID{}, err
		}
		now, err := next.Stat(".")
		if err != nil || !os.SameFile(fi, now) {
			_ = next.Close()
			return nil, fileID{}, errOwnership
		}
		if create {
			if err := syncRoot(parent); err != nil {
				_ = next.Close()
				return nil, fileID{}, err
			}
		}
		id = identityOf(now)
		if parent != root {
			_ = parent.Close()
		}
		parent = next
	}
	result := parent
	parent = root
	return result, id, nil
}

func syncRoot(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func (r *ReplacementRecovery) writePrivate(root *os.Root, name string, data []byte, step string) error {
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(data); err == nil {
		err = r.boundary(step)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		_ = root.Remove(name) // an unpublished private temp file only
		return errors.Join(err, closeErr)
	}
	return nil
}

// Publish without overwriting an unexpected existing intent.
func (r *ReplacementRecovery) publishIntent(state *os.Root, nonce string, data []byte) error {
	tmp := ".tv-replacement-" + nonce
	if err := r.writePrivate(state, tmp, data, "journal-sync"); err != nil {
		return err
	}
	if err := state.Link(tmp, journalName); err != nil {
		_ = state.Remove(tmp)
		return err
	}
	if err := state.Remove(tmp); err != nil {
		return err
	}
	if err := r.boundary("journal-dir-sync"); err != nil {
		return err
	}
	return syncRoot(state)
}

func readIntent(state *os.Root) ([]byte, error) {
	fi, err := state.Lstat(journalName)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Mode() != 0600 || fi.Size() <= 0 || fi.Size() > maxJournalBytes {
		return nil, errOwnership
	}
	st := fi.Sys().(*syscall.Stat_t)
	if st.Nlink != 1 || int(st.Uid) != os.Geteuid() {
		return nil, errOwnership
	}
	f, err := state.OpenFile(journalName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	now, err := f.Stat()
	if err != nil || !os.SameFile(fi, now) || now.Mode() != 0600 || now.Size() != fi.Size() {
		return nil, errOwnership
	}
	data, err := io.ReadAll(io.LimitReader(f, maxJournalBytes+1))
	if err != nil || int64(len(data)) != fi.Size() {
		return nil, errOwnership
	}
	return data, nil
}

func (in *replacementIntent) temp(i int, backup bool) string {
	return fmt.Sprintf(".tv-replacement-%s-%d-%t", in.Nonce, i, backup)
}

// Staging files stay private until the journal is durable. A crash between
// chmod and rename is safe, because both modes are accepted on a stage.
func renameStage(parent *os.Root, stage, name string, expected stubEvidence) error {
	f, err := parent.OpenFile(stage, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || identityOf(fi) != expected.ID || fi.Sys().(*syscall.Stat_t).Nlink != 1 {
		return errOwnership
	}
	if err := f.Chmod(expected.Mode); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return parent.Rename(stage, name)
}
