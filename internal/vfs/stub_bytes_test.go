package vfs

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestReadStubBytesAcceptsOnlySmallRegularFiles(t *testing.T) {
	dir := t.TempDir()
	data := bytes.Repeat([]byte{'a'}, 64<<10)
	valid := filepath.Join(dir, "valid.mkv")
	if err := os.WriteFile(valid, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, info, err := ReadStubBytes(valid)
	if err != nil || info == nil || !bytes.Equal(got, data) {
		t.Fatalf("read a regular stub of size %d: read %d bytes, err=%v", len(data), len(got), err)
	}

	symlink := filepath.Join(dir, "link.mkv")
	if err := os.Symlink(valid, symlink); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.mkv")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	large := filepath.Join(dir, "large.mkv")
	if err := os.WriteFile(large, append(data, 'a'), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{symlink, fifo, large} {
		if got, _, err := ReadStubBytes(path); err == nil {
			t.Errorf("%s returned %d bytes, want rejection", filepath.Base(path), len(got))
		}
	}
}
