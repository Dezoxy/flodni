package usenet

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
)

type encryptedReadSource struct {
	*stubSource
	playback []string
	hints    []string
	afterGet func()
}

func (s *encryptedReadSource) FetchPlayback(ctx context.Context, id string) (Article, error) {
	if err := ctx.Err(); err != nil {
		return Article{}, err
	}
	s.mu.Lock()
	a, ok := s.articles[id]
	s.playback = append(s.playback, id)
	s.mu.Unlock()
	if s.afterGet != nil {
		s.afterGet()
	}
	if !ok {
		return Article{}, io.ErrUnexpectedEOF
	}
	return a, nil
}

func (s *encryptedReadSource) Prefetch(id string) { s.hints = append(s.hints, id) }

func testCiphertext(t *testing.T, size int) ([]byte, []byte, *archiveKey) {
	t.Helper()
	plain := make([]byte, size)
	for i := range plain {
		plain[i] = byte(i % 251)
	}
	crypt := &archiveKey{
		key: []byte("0123456789ABCDEF0123456789ABCDEF"),
		iv:  [aes.BlockSize]byte{0xfa, 0xce},
	}
	block, err := aes.NewCipher(crypt.key)
	if err != nil {
		t.Fatal(err)
	}
	packed := make([]byte, (len(plain)+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize)
	copy(packed, plain)
	cipher.NewCBCEncrypter(block, crypt.iv[:]).CryptBlocks(packed, packed)
	return plain, packed, crypt
}

func testEncryptedRead(t *testing.T, size, stride int, cuts ...int) (*Library, *File, *encryptedReadSource, []byte) {
	t.Helper()
	plain, packed, crypt := testCiphertext(t, size)
	source := &encryptedReadSource{stubSource: &stubSource{articles: make(map[string]Article)}}
	file := &File{Name: "test.mkv", Size: int64(size), crypt: crypt}
	start := 0
	for volume, end := range append(cuts, len(packed)) {
		const header = "frame"
		body := append([]byte(header), packed[start:end]...)
		body = append(body, "tail"...)
		count := (len(body) + stride - 1) / stride
		s := span{Size: int64(len(body)), Stride: int64(stride), Offset: int64(len(header)), Length: int64(end - start)}
		for i := range count {
			id := fmt.Sprintf("%d-%d@test", volume, i)
			pos := i * stride
			s.IDs = append(s.IDs, id)
			source.articles[id] = Article{Data: body[pos:min(pos+stride, len(body))], Size: s.Size, Begin: int64(pos), Part: i + 1, Total: count}
		}
		file.spans = append(file.spans, s)
		start = end
	}
	return &Library{source: source}, file, source, plain
}

func TestEncryptedReadRandomRanges(t *testing.T) {
	l, f, source, plain := testEncryptedRead(t, 18793, 1023, 29, 2111, 2113, 9214)
	before := make(map[string][]byte, len(source.articles))
	for id, article := range source.articles {
		before[id] = slices.Clone(article.Data)
	}
	check := func(off, count int) {
		buf := bytes.Repeat([]byte{0x7f}, count)
		n, err := l.ReadAt(t.Context(), f, buf, int64(off))
		want := max(0, min(len(plain)-off, count))
		if n != want || (want == count && err != nil) || (want < count && !errors.Is(err, io.EOF)) {
			t.Errorf("seek %d read %d/%d, error %v", off, n, want, err)
			return
		}
		start := min(off, len(plain))
		if !bytes.Equal(buf[:n], plain[start:start+n]) || !bytes.Equal(buf[n:], bytes.Repeat([]byte{0x7f}, count-n)) {
			t.Errorf("seek %d returned different bytes or wrote beyond its result", off)
		}
	}
	for _, off := range []int{0, 1, 15, 16, 17, 26, 29, 1023, 2109, 2111, 2113, 9214, len(plain) - 5, len(plain), len(plain) + 1} {
		check(off, 39)
	}
	check(len(plain), 0)
	check(0, len(plain)+13)
	var workers sync.WaitGroup
	for i := range 8 {
		workers.Go(func() {
			random := rand.New(rand.NewPCG(uint64(i), 17))
			for range 16 {
				check(random.IntN(len(plain)), random.IntN(len(plain)+1))
			}
		})
	}
	workers.Wait()
	if len(source.calls) != 0 || len(source.playback) == 0 {
		t.Fatal("encrypted playback did not use the playback fetcher")
	}
	for id, article := range source.articles {
		if !bytes.Equal(before[id], article.Data) {
			t.Fatalf("playback changed cached article %s", id)
		}
	}
}

func TestEncryptedReadBoundedFetchesAndPrefetch(t *testing.T) {
	l, f, source, plain := testEncryptedRead(t, 81, 8, 31, 33)
	buf := make([]byte, 5)
	// This read needs [16,48) ciphertext. From 31 to 33 it crosses two
	// volume cuts within one AES block. It shouldn't fetch the ciphertext
	// before the CBC predecessor or after the final required block.
	n, err := l.ReadAt(t.Context(), f, buf, 34)
	want := []string{"0-2@test", "0-3@test", "0-4@test", "1-0@test", "2-0@test", "2-1@test", "2-2@test"}
	if n != len(buf) || err != nil || !bytes.Equal(buf, plain[34:39]) || !slices.Equal(source.playback, want) {
		t.Fatalf("seek used playback %v and read %d, error %v", source.playback, n, err)
	}
	l.PrefetchNext(f, 38)
	if !slices.Equal(source.hints, []string{"2-3@test"}) {
		t.Fatalf("prefetch repeated a ciphertext article or missed the next: %v", source.hints)
	}
	l.PrefetchNext(f, f.Size-1)
	if len(source.hints) != 1 {
		t.Fatal("prefetch followed plaintext EOF")
	}
}

func TestEncryptedReadMalformedAndCanceledArticle(t *testing.T) {
	for _, fault := range []string{"short", "offset", "missing", "canceled"} {
		t.Run(fault, func(t *testing.T) {
			l, f, source, plain := testEncryptedRead(t, 93, 25, 30, 66)
			const second = "0-1@test"
			a := source.articles[second]
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantErr := ErrUnsupported
			switch fault {
			case "short":
				a.Data = a.Data[:1]
				source.articles[second] = a
			case "offset":
				a.Begin++
				source.articles[second] = a
			case "missing":
				delete(source.articles, second)
				wantErr = io.ErrUnexpectedEOF
			case "canceled":
				source.afterGet = func() {
					if len(source.playback) == 2 {
						cancel()
					}
				}
				wantErr = context.Canceled
			}
			buf := bytes.Repeat([]byte{0x7f}, len(plain))
			n, err := l.ReadAt(ctx, f, buf, 0)
			if n != 16 || !errors.Is(err, wantErr) || !bytes.Equal(buf[:n], plain[:n]) || buf[n] != 0x7f || len(source.playback) != 2 {
				t.Fatalf("corrupt read returned %d bytes, %v, and fetched %v", n, err, source.playback)
			}
		})
	}
}

func TestEncryptedMemberVerifiedBoundary(t *testing.T) {
	plain, packed, crypt := testCiphertext(t, 231)
	for _, tc := range []struct{ first, last, wantFirst, wantLast int }{
		{0, 63, 0, 48},
		{145, len(packed), 176, len(plain)},
		{144, len(packed), 160, len(plain)},
		{145, 177, 0, 0},
		{224, len(packed), 0, 0},
	} {
		original := slices.Clone(packed)
		b := verifiedBoundary{offset: int64(tc.first), data: packed[tc.first:tc.last]}
		verified, err := decryptMemberBoundary(crypt, b, int64(len(plain)))
		if err != nil || verified.offset != int64(tc.wantFirst) || !bytes.Equal(verified.data, plain[tc.wantFirst:tc.wantLast]) || !bytes.Equal(packed, original) {
			t.Fatalf("boundary %d:%d returned offset %d, %d bytes, error %v", tc.first, tc.last, verified.offset, len(verified.data), err)
		}
	}
}
