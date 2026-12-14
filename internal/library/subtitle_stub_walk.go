package library

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// SubtitleStub records a physical movie or TV stub. A missing hash denotes
// a malformed, unsafe or concurrently removed candidate.
type SubtitleStub struct {
	Kind, Path, Hash string
	FileID           int
	Size             int64
}

// WalkSubtitleStubs examines each physical MKV candidate once without using the
// mount or following symlinks. A missing media subdirectory is empty. Other
// directory and read errors stop the census rather than presenting it as complete.
// Check can yield between physical entries while the directory remains open.
func WalkSubtitleStubs(ctx context.Context, source string, check func() error, visit func(SubtitleStub) error) error {
	progress := check
	check = func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if progress != nil {
			return progress()
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	if source == "" {
		return os.ErrInvalid
	}
	source, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	root, err := os.OpenFile(source, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for _, kind := range []string{"movies", "tv"} {
		if err := check(); err != nil {
			return err
		}
		dir, err := openSubtitleDirectory(root, kind)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = walkSubtitleDirectory(dir, source, []string{kind}, check, visit)
		_ = dir.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func openSubtitleDirectory(parent *os.File, name string) (*os.File, error) {
	fd, err := unix.Openat(int(parent.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

func walkSubtitleDirectory(dir *os.File, source string, parts []string, check func() error, visit func(SubtitleStub) error) error {
	if len(parts) > 128 {
		return os.ErrInvalid
	}
	for {
		if err := check(); err != nil {
			return err
		}
		entries, err := dir.ReadDir(128)
		for _, entry := range entries {
			if err := check(); err != nil {
				return err
			}
			child := append(parts, entry.Name())
			path := filepath.Join(source, filepath.Join(child...))
			if len(path) > 4096 || strings.ContainsRune(entry.Name(), '\\') {
				return os.ErrInvalid
			}
			if entry.IsDir() {
				next, err := openSubtitleDirectory(dir, entry.Name())
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return err
				}
				err = walkSubtitleDirectory(next, source, child, check, visit)
				_ = next.Close()
				if err != nil {
					return err
				}
				continue
			}
			if !strings.EqualFold(filepath.Ext(path), ".mkv") {
				continue
			}
			item, err := inspectSubtitleStub(source, path, child)
			if err != nil && !errors.Is(err, os.ErrInvalid) && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, unix.ELOOP) {
				return err
			}
			if err := visit(item); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
