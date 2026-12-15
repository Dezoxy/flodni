package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"flodni/internal/usenet"
)

const configLine = "{\"address\":\"localhost:563\",\"username\":\"reader\",\"password\":\"fixture\"}\n"

func TestInvalidInput(t *testing.T) {
	for i, input := range []string{
		"{}", "{}\n<nzb/>", configLine + "<nzb>", configLine + "garbage",
		strings.TrimSpace(configLine) + "{}\n", strings.Repeat(" ", 16<<10) + configLine,
		configLine + strings.Repeat("x", usenet.MaxNZBBytes+1),
	} {
		if got := run(t.Context(), strings.NewReader(input)); got != 2 {
			t.Errorf("case %d: got %d", i, got)
		}
	}
}

type fixture struct {
	middle error
	calls  []string
}

func (*fixture) CheckAvailable(ctx context.Context, _ []string) error {
	return ctx.Err()
}

func (f *fixture) Fetch(_ context.Context, id string) (usenet.Article, error) {
	f.calls = append(f.calls, id)
	data := make([]byte, 4096)
	copy(data, "\x1a\x45\xdf\xa3")
	part := 1
	switch id {
	case "small@test":
		return usenet.Article{Part: 1, Size: 4096, Data: data}, nil
	case "head@test":
	case "mid@test":
		if f.middle != nil {
			return usenet.Article{}, f.middle
		}
		part = 2
	case "end@test":
		part = 3
	default:
		return usenet.Article{}, io.ErrUnexpectedEOF
	}
	return usenet.Article{Data: data, Part: part, Total: 3, Size: 12288, Begin: int64(part-1) * 4096}, nil
}

func TestProbeLargest(t *testing.T) {
	const nzb = `<nzb>
 <file subject="a.mkv"><segments><segment number="1">small@test</segment></segments></file>
 <file subject="b.mkv"><segments>
 <segment number="1">head@test</segment><segment number="2">mid@test</segment>
 <segment number="3">end@test</segment></segments></file></nzb>`
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	for _, tc := range []struct {
		err  error
		want int
	}{{nil, 0}, {usenet.ErrUnsupported, 3}, {io.ErrUnexpectedEOF, 4}} {
		f := &fixture{middle: tc.err}
		if got := probe(t.Context(), f, []byte(nzb)); got != tc.want {
			t.Errorf("got %d, want %d", got, tc.want)
		}
		if tc.want == 0 && strings.Join(f.calls, ",") != "small@test,head@test,end@test,head@test,mid@test,end@test" {
			t.Fatalf("wrong article sample order: %v", f.calls)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Fatal("temporary catalog not cleaned up")
		}
	}
}

func TestCancelledInput(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := run(ctx, r); got != 4 {
		t.Fatalf("cancelled read returned %d", got)
	}
}

type encryptedProbeArticles map[string]usenet.Article

func (a encryptedProbeArticles) Fetch(ctx context.Context, id string) (usenet.Article, error) {
	if err := ctx.Err(); err != nil {
		return usenet.Article{}, err
	}
	if article, ok := a[id]; ok {
		return article, nil
	}
	return usenet.Article{}, io.ErrUnexpectedEOF
}

func (encryptedProbeArticles) CheckAvailable(ctx context.Context, _ []string) error { return ctx.Err() }

func makeEncryptedProbeFixture(t *testing.T, password string) encryptedProbeArticles {
	t.Helper()
	const rounds = 1024
	salt, iv := []byte("probe-test-salt!"), []byte("probe-test-iv!!!")
	k, err := pbkdf2.Key(sha256.New, password, salt, rounds, 32)
	if err != nil {
		t.Fatal(err)
	}
	fullCheck, err := pbkdf2.Key(sha256.New, password, salt, rounds+32, 32)
	if err != nil {
		t.Fatal(err)
	}
	var check [8]byte
	for i, b := range fullCheck {
		check[i%len(check)] ^= b
	}
	sum := sha256.Sum256(check[:])
	encryption := slices.Concat([]byte{1, 0, 1, 10}, salt, iv, check[:], sum[:4])

	video := make([]byte, 128)
	copy(video, "\x1a\x45\xdf\xa3\x8b\x42\x82\x88matroska"+
		"\x18\x53\x80\x67\xff\x16\x54\xae\x6b\x8e\xae\x8c\x83\x81\x01\x86\x87V_CODEC"+
		"\x1f\x43\xb6\x75\x84")
	const logicalSize = 119
	block, err := aes.NewCipher(k)
	if err != nil {
		t.Fatal(err)
	}
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(video, video)
	header := func(data []byte) []byte {
		raw := binary.AppendUvarint(nil, uint64(len(data)))
		raw = append(raw, data...)
		return slices.Concat(binary.LittleEndian.AppendUint32(nil, crc32.ChecksumIEEE(raw)), raw)
	}
	const name = "fixture.mkv"
	source := encryptedProbeArticles{}
	for i, id := range []string{"vol1@test", "vol2@test"} {
		main, file, end := []byte{1, 0, 1}, []byte{2, 0x13}, []byte{5, 0, 1}
		data := video[:65]
		if i == 1 {
			main, file, end = []byte{1, 0, 3, 1}, []byte{2, 0x0b}, []byte{5, 0, 0}
			data = video[65:]
		}
		file = append(file, byte(len(encryption)+1), byte(len(data)), 0, logicalSize, 0, 0, 0, byte(len(name)))
		file = append(file, name...)
		file = append(file, byte(len(encryption)))
		file = append(file, encryption...)
		volume := slices.Concat([]byte("Rar!\x1a\x07\x01\x00"), header(main), header(file), data, header(end))
		source[id] = usenet.Article{Part: 1, Size: int64(len(volume)), Data: volume}
	}
	return source
}

func TestProbeEncryptedStoredArchive(t *testing.T) {
	const nzb = `<nzb><head><meta type="password">probe-synthetic</meta></head>
<file subject="video.part1.rar"><segments><segment number="1">vol1@test</segment></segments></file>
<file subject="video.part2.rar"><segments><segment number="1">vol2@test</segment></segments></file></nzb>`
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	source := makeEncryptedProbeFixture(t, "probe-synthetic")
	if got := probe(t.Context(), source, []byte(nzb)); got != 0 {
		t.Fatalf("encrypted probe returned %d", got)
	}
	if got := probe(t.Context(), source, []byte(strings.Replace(nzb, "probe-synthetic", "probe-wrong", 1))); got != unavailable {
		t.Fatalf("wrong password returned %d", got)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("encrypted probe retained temporary catalog state")
	}
}
