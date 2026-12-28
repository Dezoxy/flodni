package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"flodni/internal/warmup"
)

func TestAuditCacheCommand(t *testing.T) {
	dir := t.TempDir()
	hash := strings.Repeat("a", 40)
	if err := os.WriteFile(filepath.Join(dir, hash+"-1.warmup"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		args []string
		code int
	}{
		{"usage", nil, 2}, {"extra", []string{dir, "private"}, 2}, {"empty", []string{t.TempDir()}, 2},
		{"missing", []string{filepath.Join(dir, "private")}, 2}, {"no proof", []string{dir}, 1}, {"cancel", []string{dir}, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.name == "cancel" {
				cancel()
			}
			var out, diagnostics bytes.Buffer
			if code := auditCacheMain(ctx, test.args, &out, &diagnostics); code != test.code {
				t.Fatalf("status %d, want %d", code, test.code)
			}
			for _, s := range []string{"private", hash, dir} {
				if strings.Contains(out.String()+diagnostics.String(), s) {
					t.Fatal("command echoed an argument or cache contents")
				}
			}
			if len(test.args) != 1 {
				if out.Len() != 0 || diagnostics.Len() == 0 {
					t.Fatal("expected usage on stderr only")
				}
				return
			}
			var report warmup.AuditReport
			if err := json.Unmarshal(out.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			if test.name == "no proof" && report.MissingProof != 1 || test.name == "cancel" && !report.Canceled {
				t.Fatalf("unexpected report: %+v", report)
			}
		})
	}
}

// Build a tiny, independent v1 head fixture without initializing the cache.
func TestAuditCacheCommandResult(t *testing.T) {
	dir := t.TempDir()
	hash := strings.Repeat("b", 40)
	path := filepath.Join(dir, hash+"-1.warmup")
	header := []byte("FLDCHK01" + hash)
	for _, n := range []uint64{1, 1, 0, 0, 1, 1 << 20} {
		header = binary.BigEndian.AppendUint64(header, n)
	}
	data := binary.BigEndian.AppendUint64(header, 0)
	data = binary.BigEndian.AppendUint64(data, 1)
	digest := sha256.Sum256(append(data, 'a'))
	if err := os.WriteFile(path+".checks", append(header, digest[:]...), 0600); err != nil {
		t.Fatal(err)
	}
	for i, b := range []byte("ab") {
		if err := os.WriteFile(path, []byte{b}, 0600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if code := auditCacheMain(t.Context(), []string{dir}, &out, io.Discard); code != i {
			t.Fatalf("status %d, want %d", code, i)
		}
		var report warmup.AuditReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Matched != int64(1-i) || report.Mismatched != int64(i) {
			t.Fatalf("report %+v, %v", report, err)
		}
	}
}
