package daemon

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

const usenetArchiveKeyEnv = "FLODNI_USENET_ARCHIVE_KEY_FILE"

// The recovery key never goes through the panel configuration or its logs.
func loadUsenetArchiveKey(source, path string) ([]byte, error) {
	if !filepath.IsAbs(path) || !outsideUsenetSource(source, path) {
		return nil, errors.New("Usenet archive key file must be outside the source directory")
	}
	fd, err := unix.Openat2(unix.AT_FDCWD, path, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_NO_SYMLINKS,
	})
	if err != nil {
		return nil, errors.New("cannot open Usenet archive key file")
	}
	file := os.NewFile(uintptr(fd), "Usenet archive key")
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || info.Mode() != 0o400 {
		return nil, errors.New("Usenet archive key must be a regular file readable only by its owner")
	}

	var encoded [66]byte // 64 hex digits, optional LF and one oversize byte.
	defer clear(encoded[:])
	n, err := io.ReadFull(file, encoded[:])
	if err != io.ErrUnexpectedEOF || n != 64 && !(n == 65 && encoded[64] == '\n') {
		return nil, errors.New("Usenet archive key must contain 64 hexadecimal digits")
	}
	var zero [32]byte
	key := make([]byte, len(zero))
	if _, err := hex.Decode(key, encoded[:64]); err != nil || bytes.Equal(key, zero[:]) {
		clear(key)
		return nil, errors.New("Usenet archive key must contain a nonzero 32-byte value in hexadecimal")
	}
	return key, nil
}
