package daemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestSubtitlePassCLIValidCommands(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	const dir = "/state/STATE"
	for _, tc := range []struct {
		args   []string
		id     string
		budget int64
	}{
		{args: []string{"status"}},
		{args: []string{"dry-run"}},
		{args: []string{"dry-run", "--id", id}, id: id},
		{args: []string{"verified-local", "--id", id}, id: id},
		{args: []string{"verify", "--id", id}, id: id},
		{args: []string{"pause", "--id", id}, id: id},
		{args: []string{"resume", "--id", id}, id: id},
		{args: []string{"stop", "--id", id}, id: id},
		{args: []string{"bounded-fetch", "--id", id, "--budget-bytes", "10737418240"}, id: id, budget: 10 << 30},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			var out, stderr bytes.Buffer
			var called bool
			got := subtitlePassMain(append(append([]string{}, tc.args...), "--state-dir", dir), nil, &out, &stderr,
				func(gotDir string, req subtitlePassRequest) (subtitlePassStatus, error) {
					called = true
					if gotDir != dir || req.Action != tc.args[0] || req.ID != tc.id || req.Budget != tc.budget {
						t.Fatalf("wrong command: dir=%q req=%+v", gotDir, req)
					}
					return subtitlePassStatus{ID: tc.id, State: "idle"}, nil
				})
			var status subtitlePassStatus
			if got != 0 || !called || stderr.Len() != 0 || json.Unmarshal(out.Bytes(), &status) != nil ||
				status.ID != tc.id || status.State != "idle" || strings.Count(out.String(), "\n") != 1 {
				t.Fatalf("invalid response: %d %q %q", got, out.String(), stderr.String())
			}
		})
	}
}

func TestSubtitlePassCLIPriority(t *testing.T) {
	const digest = "f000000000000000000000000000000000000000000000000000000000000001"
	args := []string{"dry-run", "--per-kind", "100", "--priority-stdin"}
	_, req, ok := parseSubtitlePassArgs(args, strings.NewReader(digest+"\r\n"))
	if !ok || req.PerKind != 100 || len(req.Priority) != 1 || req.Priority[0][0] != 0xf0 || req.Priority[0][31] != 1 {
		t.Fatal("valid priority digest was not accepted")
	}
	var limit strings.Builder
	for i := 1; i <= 201; i++ {
		fmt.Fprintf(&limit, "%064x\n", i)
	}
	for _, input := range []string{"", "\n", strings.Repeat("0", 64), digest + "\n" + strings.ToUpper(digest), strings.Repeat("x", 4096), limit.String()} {
		if _, _, ok := parseSubtitlePassArgs(args, strings.NewReader(input)); ok {
			t.Fatal("invalid priority list was accepted")
		}
	}
	_, max, ok := parseSubtitlePassArgs(args, strings.NewReader(limit.String()[:200*65]))
	if !ok || len(max.Priority) != 200 {
		t.Fatal("200 unique priorities were refused")
	}
}

func TestSubtitlePassCLIRejectsInvalidOrPrivateInputs(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	const private = "private-path-or-value"
	for _, args := range [][]string{
		nil, {private}, {"status", "--id", id}, {"status", "--state-dir", private},
		{"status", "--state-dir", "/state", "--state-dir", "/other"},
		{"status", "--priority-stdin"}, {"pause"}, {"verify", "--id", private},
		{"dry-run", "--per-kind", "0"}, {"dry-run", "--per-kind", "50001"}, {"dry-run", "--priority-stdin"},
		{"dry-run", "--per-kind", "2", "--priority-stdin", "--priority-stdin"},
		{"bounded-fetch", "--id", id}, {"bounded-fetch", "--id", id, "--budget-bytes", "0"},
		{"bounded-fetch", "--id", id, "--budget-bytes", "9223372036854775808"},
		{"bounded-fetch", "--id", id, "--budget-bytes", "+1"},
		{"stop", "--id", id, "--budget-bytes", "1"},
	} {
		var out, stderr bytes.Buffer
		code := subtitlePassMain(args, strings.NewReader(private), &out, &stderr, func(string, subtitlePassRequest) (subtitlePassStatus, error) {
			t.Fatal("invalid arguments reached the daemon")
			return subtitlePassStatus{}, nil
		})
		if code != 2 || out.Len() != 0 || stderr.Len() == 0 || strings.Contains(stderr.String(), private) {
			t.Fatalf("unexpected invalid request response %d %q %q", code, out.String(), stderr.String())
		}
	}
	var out, stderr bytes.Buffer
	code := subtitlePassMain([]string{"status"}, nil, &out, &stderr, func(string, subtitlePassRequest) (subtitlePassStatus, error) {
		return subtitlePassStatus{}, errors.New(private)
	})
	if code != 1 || out.Len() != 0 || strings.Contains(stderr.String(), private) {
		t.Fatalf("unexpected daemon error response %d %q %q", code, out.String(), stderr.String())
	}
}

func TestSubtitlePassCLIStateDirUsesEntrypointRootPrecedence(t *testing.T) {
	t.Setenv("FLODNI_ROOT_PATH", "/new")
	t.Setenv("TIRAMISU_ROOT_PATH", "/old")
	t.Setenv("GOSTREAM_ROOT_PATH", "/older")
	t.Setenv("FLODNI_STATE_DIR", "/wrapper-only")
	for _, tc := range []struct{ clear, want string }{
		{"", "/new/STATE"}, {"FLODNI_ROOT_PATH", "/old/STATE"}, {"TIRAMISU_ROOT_PATH", "/older/STATE"},
	} {
		if tc.clear != "" {
			t.Setenv(tc.clear, "")
		}
		dir, _, ok := parseSubtitlePassArgs([]string{"status"}, nil)
		if !ok || dir != tc.want {
			t.Fatalf("state directory = %q, want %q", dir, tc.want)
		}
	}
}
