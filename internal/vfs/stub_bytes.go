package vfs

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

const maxStubBytes = 64 << 10

// ReadStubBytes reads a small regular stub without following a symlink at its
// last component. Verify the opened file to catch a replacement during Open.
func ReadStubBytes(path string) ([]byte, os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > maxStubBytes {
		return nil, nil, fmt.Errorf("expected a regular stub of at most %d bytes", maxStubBytes)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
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
