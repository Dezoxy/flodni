// Command usenetprobe samples a single NZB without running the daemon.
// Input is one provider JSON line followed by the raw NZB. The exit code
// and a success token are the entire public interface.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"

	"flodni/internal/usenet"
)

const (
	invalid     = 2
	unavailable = 3
	failed      = 4
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), usenet.AdmissionTimeout)
	code := run(ctx, os.Stdin)
	cancel()
	if code == 0 {
		if _, err := io.WriteString(os.Stdout, "OK\n"); err != nil {
			code = failed
		}
	}
	os.Exit(code)
}

func run(ctx context.Context, in io.Reader) int {
	const limit = 16 << 10
	var cfg struct{ Address, Username, Password string }
	var nzb []byte
	// Bound even a stalled stdin pipe. Never create state until EOF.
	ready := make(chan int)
	go func() {
		finish := func(code int) {
			select {
			case ready <- code:
			case <-ctx.Done():
				clear(nzb)
			}
		}
		r := bufio.NewReaderSize(in, limit+1)
		line, err := r.ReadSlice('\n')
		if err != nil {
			if errors.Is(err, bufio.ErrBufferFull) || errors.Is(err, io.EOF) {
				finish(invalid)
			} else {
				finish(failed)
			}
			return
		}
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
			finish(invalid)
			return
		}
		nzb, err = io.ReadAll(io.LimitReader(r, usenet.MaxNZBBytes+1))
		if err != nil {
			finish(failed)
			return
		}
		if len(nzb) > usenet.MaxNZBBytes {
			finish(invalid)
			return
		}
		finish(0)
	}()
	select {
	case <-ctx.Done():
		return failed
	case code := <-ready:
		defer clear(nzb)
		if code != 0 {
			return code
		}
	}
	provider, err := usenet.NewProvider(ctx, cfg.Address, cfg.Username, cfg.Password)
	if err != nil {
		return invalid
	}
	code := probe(ctx, provider, nzb)
	if provider.Close() != nil || ctx.Err() != nil {
		return failed
	}
	return code
}

func probe(ctx context.Context, source usenet.Fetcher, nzb []byte) (code int) {
	dir, err := os.MkdirTemp("", "usenetprobe-")
	if err != nil {
		return failed
	}
	defer func() {
		if os.RemoveAll(dir) != nil {
			code = failed
		}
	}()
	// This probe owns a temporary catalog, so it needs no recovery secret.
	var key [32]byte
	defer clear(key[:])
	if _, err := rand.Read(key[:]); err != nil {
		return failed
	}
	library, err := usenet.OpenWithArchiveKey(dir, source, usenet.DefaultCatalogQuotaBytes, key[:])
	if err != nil {
		return failed
	}
	release, err := library.Add(ctx, nzb)
	if err != nil {
		return classify(err)
	}
	largest := release.Files[0]
	for _, file := range release.Files[1:] {
		if file.Size > largest.Size {
			largest = file
		}
	}
	b := make([]byte, min(largest.Size, 4096))
	last := largest.Size - int64(len(b))
	for _, off := range []int64{0, last / 2, last} {
		n, err := library.ReadAt(ctx, largest, b, off)
		if err != nil {
			return classify(err)
		}
		if n != len(b) {
			return failed
		}
	}
	return 0
}

func classify(err error) int {
	switch {
	case errors.Is(err, usenet.ErrInvalidNZB):
		return invalid
	case errors.Is(err, usenet.ErrUnsupported):
		return unavailable
	default:
		return failed
	}
}
