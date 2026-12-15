package main

import (
	"context"
	"io"
	"os"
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
