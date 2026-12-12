package vfs

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

const maxStubBytes = 64 << 10

// ReadStubBytes reads a small regular stub without following a symlink at its
// last component. Verify the opened file to catch a replacement during Open.
func ReadStubBytes(path string) ([]byte, os.FileInfo, error) {
	return readStubBytes(path, os.Lstat, os.OpenFile)
}

// ReadStubBytesAt reads a small regular stub confined to root, with the same
// final symlink and identity checks as ReadStubBytes.
func ReadStubBytesAt(root *os.Root, rel string) ([]byte, os.FileInfo, error) {
	if !filepath.IsLocal(rel) || rel == "." {
		return nil, nil, os.ErrInvalid
	}
	return readStubBytes(rel, root.Lstat, root.OpenFile)
}

func readStubBytes(path string, lstat func(string) (os.FileInfo, error), openFile func(string, int, os.FileMode) (*os.File, error)) ([]byte, os.FileInfo, error) {
	before, err := lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > maxStubBytes {
		return nil, nil, fmt.Errorf("expected a regular stub of at most %d bytes", maxStubBytes)
	}
	f, err := openFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }() // read-only descriptor
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(info, before) || info.Size() > maxStubBytes {
		return nil, nil, fmt.Errorf("stub changed while opening")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxStubBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if len(data) > maxStubBytes {
		return nil, nil, fmt.Errorf("stub exceeds %d bytes", maxStubBytes)
	}
	return data, info, nil
}
