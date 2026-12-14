package daemon

import (
	"bufio"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

const subtitlePassHelp = `Usage:
  flodni subtitle-plans status
  flodni subtitle-plans dry-run [--id ID] [--per-kind N [--priority-stdin]]
  flodni subtitle-plans verified-local|verify|pause|resume|stop --id ID
  flodni subtitle-plans bounded-fetch --id ID --budget-bytes N

All actions accept --state-dir DIR to select the daemon's state directory.
Use the current 32-character hexadecimal ID to replace a dry-run snapshot.
Priority input accepts up to 200 unique nonzero 64-character hexadecimal digests,
one per line. A successful command prints one JSON status object.
`

const subtitlePassPriorityLimit = 200

func subtitlePassDefaultDir() string {
	for _, name := range []string{"FLODNI_ROOT_PATH", "TIRAMISU_ROOT_PATH", "GOSTREAM_ROOT_PATH"} {
		if root := os.Getenv(name); root != "" {
			return filepath.Join(root, "STATE")
		}
	}
	// The Docker entrypoint passes --path /state by default. Native
	// startup defaults to the executable directory. With a custom native
	// --path, specify --state-dir explicitly.
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "/state/STATE"
	}
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "STATE")
	}
	return "/home/pi/STATE"
}

func subtitlePassMain(args []string, stdin io.Reader, stdout, stderr io.Writer, call func(string, subtitlePassRequest) (subtitlePassStatus, error)) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		if _, err := fmt.Fprint(stdout, subtitlePassHelp); err != nil {
			return 1
		}
		return 0
	}
	dir, req, valid := parseSubtitlePassArgs(args, stdin)
	if !valid {
		_, _ = fmt.Fprintln(stderr, "flodni subtitle-plans: invalid request; see --help")
		return 2
	}
	status, err := call(dir, req)
	if err != nil {
		message := "local maintenance command failed"
		switch {
		case errors.Is(err, errSubtitlePassUnavailable):
			message = "subtitle maintenance unavailable"
		case errors.Is(err, errSubtitlePassConflict):
			message = "maintenance action conflicts with the current snapshot"
		case errors.Is(err, errSubtitlePassInvalid):
			message = "invalid maintenance request"
		}
		_, _ = fmt.Fprintln(stderr, "flodni subtitle-plans:", message)
		return 1
	}
	if err := json.NewEncoder(stdout).Encode(status); err != nil {
		_, _ = fmt.Fprintln(stderr, "flodni subtitle-plans: could not write status")
		return 1
	}
	return 0
}

func parseSubtitlePassArgs(args []string, stdin io.Reader) (dir string, req subtitlePassRequest, valid bool) {
	if len(args) == 0 {
		return "", req, false
	}
	req.Action = args[0]
	switch req.Action {
	case "status", subtitlePassDry, subtitlePassLocal, subtitlePassPeers, subtitlePassVerify, "pause", "resume", "stop":
	default:
		return "", req, false
	}
	seen := make(map[string]bool)
	for i := 1; i < len(args); i++ {
		name := args[i]
		if seen[name] {
			return "", req, false
		}
		seen[name] = true
		if name == "--priority-stdin" {
			continue
		}
		i++
		if i >= len(args) {
			return "", req, false
		}
		value := args[i]
		switch name {
		case "--state-dir":
			if !filepath.IsAbs(value) {
				return "", req, false
			}
			dir = filepath.Clean(value)
		case "--id":
			id, err := hex.DecodeString(value)
			if req.Action == "status" || err != nil || len(id) != 16 {
				return "", req, false
			}
			req.ID = hex.EncodeToString(id)
		case "--per-kind":
			n, err := strconv.ParseUint(value, 10, 32)
			if req.Action != subtitlePassDry || err != nil || n == 0 || n > subtitlePassItemLimit/2 {
				return "", req, false
			}
			req.PerKind = int(n)
		case "--budget-bytes":
			n, err := strconv.ParseUint(value, 10, 63)
			if req.Action != subtitlePassPeers || err != nil || n == 0 {
				return "", req, false
			}
			req.Budget = int64(n)
		default:
			return "", req, false
		}
	}
	if req.Action != "status" && req.Action != subtitlePassDry && req.ID == "" ||
		req.Action == subtitlePassPeers && req.Budget == 0 {
		return "", req, false
	}
	if seen["--priority-stdin"] {
		if req.PerKind == 0 {
			return "", req, false
		}
		var ok bool
		req.Priority, ok = readSubtitlePassPriority(stdin)
		if !ok {
			return "", req, false
		}
	}
	if dir == "" {
		dir = subtitlePassDefaultDir()
	}
	return dir, req, true
}

func readSubtitlePassPriority(input io.Reader) ([][32]byte, bool) {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 128), 128)
	seen := make(map[[32]byte]bool)
	var out [][32]byte
	for scanner.Scan() {
		var digest [32]byte
		line := scanner.Bytes()
		if len(line) != 64 || len(out) == subtitlePassPriorityLimit {
			return nil, false
		}
		if _, err := hex.Decode(digest[:], line); err != nil || digest == ([32]byte{}) || seen[digest] {
			return nil, false
		}
		seen[digest] = true
		out = append(out, digest)
	}
	return out, scanner.Err() == nil && len(out) != 0
}
