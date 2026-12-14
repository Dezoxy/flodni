//go:build linux

package daemon

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	subtitlePassSocketName     = "subtitle-pass.sock"
	subtitlePassSocketTimeout  = 2 * time.Second
	subtitlePassSocketRequest  = 16 << 10
	subtitlePassSocketResponse = 64 << 10
)

type subtitlePassSocket struct {
	listener *net.UnixListener
	dir      *os.File
	node     unix.Stat_t
	done     chan struct{}

	mu       sync.Mutex
	current  *net.UnixConn
	closed   bool
	once     sync.Once
	closeErr error
}

type subtitlePassWireRequest struct {
	Action   string   `json:"action"`
	ID       string   `json:"id,omitempty"`
	PerKind  int      `json:"per_kind,omitempty"`
	Priority []string `json:"priority,omitempty"`
	Budget   int64    `json:"budget,omitempty"`
}

type subtitlePassWireReply struct {
	Status subtitlePassStatus `json:"status"`
	Error  string             `json:"error,omitempty"`
}

func startSubtitlePassSocket(dir string, pass *subtitlePass) (*subtitlePassSocket, error) {
	root, err := subtitlePassSocketDir(dir)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(root.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = root.Close()
		return nil, errSubtitlePassUnavailable
	}
	if err := removeStaleSubtitlePassSocket(root); err != nil {
		_ = root.Close()
		return nil, errSubtitlePassUnavailable
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: subtitlePassSocketPath(root), Net: "unix"})
	if err != nil {
		_ = root.Close()
		return nil, errSubtitlePassUnavailable
	}
	listener.SetUnlinkOnClose(false)
	node, err := statSubtitlePassSocket(root)
	if err != nil {
		_ = listener.Close()
		_ = root.Close()
		return nil, errSubtitlePassUnavailable
	}
	if err := unix.Fchmodat(int(root.Fd()), subtitlePassSocketName, 0600, 0); err != nil {
		_ = listener.Close()
		_ = unlinkSubtitlePassSocket(root, node)
		_ = root.Close()
		return nil, errSubtitlePassUnavailable
	}
	s := &subtitlePassSocket{listener: listener, dir: root, node: node, done: make(chan struct{})}
	go s.serve(pass)
	return s, nil
}

func subtitlePassSocketDir(dir string) (*os.File, error) {
	if dir == "" {
		return nil, errSubtitlePassUnavailable
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, errSubtitlePassUnavailable
	}
	root, err := os.OpenFile(abs, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errSubtitlePassUnavailable
	}
	var st unix.Stat_t
	if err := unix.Fstat(int(root.Fd()), &st); err != nil || st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
		_ = root.Close()
		return nil, errSubtitlePassUnavailable
	}
	return root, nil
}

func subtitlePassSocketPath(dir *os.File) string {
	// Linux follows this descriptor to the already checked directory. The
	// Unix socket address is independent of the original path length.
	return fmt.Sprintf("/proc/self/fd/%d/%s", dir.Fd(), subtitlePassSocketName)
}

func statSubtitlePassSocket(dir *os.File) (unix.Stat_t, error) {
	var node unix.Stat_t
	if err := unix.Fstatat(int(dir.Fd()), subtitlePassSocketName, &node, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return node, err
	}
	if node.Mode&unix.S_IFMT != unix.S_IFSOCK || node.Nlink != 1 || node.Uid != uint32(os.Geteuid()) {
		return node, errSubtitlePassUnavailable
	}
	return node, nil
}

func removeStaleSubtitlePassSocket(dir *os.File) error {
	node, err := statSubtitlePassSocket(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", subtitlePassSocketPath(dir), 100*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		return errSubtitlePassUnavailable
	}
	if !errors.Is(err, unix.ECONNREFUSED) {
		return err
	}
	return unlinkSubtitlePassSocket(dir, node)
}

func unlinkSubtitlePassSocket(dir *os.File, node unix.Stat_t) error {
	current, err := statSubtitlePassSocket(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if current.Dev != node.Dev || current.Ino != node.Ino {
		return errSubtitlePassUnavailable
	}
	return unix.Unlinkat(int(dir.Fd()), subtitlePassSocketName, 0)
}

func (s *subtitlePassSocket) Close() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		conn := s.current
		s.mu.Unlock()
		_ = s.listener.Close()
		if conn != nil {
			_ = conn.Close()
		}
		<-s.done
		s.closeErr = errors.Join(unlinkSubtitlePassSocket(s.dir, s.node), s.dir.Close())
	})
	return s.closeErr
}

func (s *subtitlePassSocket) serve(pass *subtitlePass) {
	defer close(s.done)
	for {
		conn, err := s.listener.AcceptUnix()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.current = conn
		s.mu.Unlock()
		serveSubtitlePassCommand(conn, pass)
		_ = conn.Close()
		s.mu.Lock()
		s.current = nil
		s.mu.Unlock()
	}
}

func subtitlePassSocketPeer(conn *net.UnixConn, uid uint32) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	matches := false
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		matches = err == nil && cred.Uid == uid
	})
	return err == nil && matches
}

func serveSubtitlePassCommand(conn *net.UnixConn, pass *subtitlePass) {
	if !subtitlePassSocketPeer(conn, uint32(os.Geteuid())) ||
		conn.SetDeadline(time.Now().Add(subtitlePassSocketTimeout)) != nil {
		return
	}
	request, err := readSubtitlePassCommand(conn)
	reply := subtitlePassWireReply{}
	if err == nil {
		reply.Status, err = pass.command(request)
	}
	switch {
	case errors.Is(err, errSubtitlePassInvalid):
		reply.Error = "invalid"
	case errors.Is(err, errSubtitlePassConflict):
		reply.Error = "conflict"
	case err != nil:
		reply.Error = "unavailable"
	}
	data, err := json.Marshal(reply)
	if err != nil || len(data) > subtitlePassSocketResponse {
		data = []byte(`{"error":"unavailable"}`)
	}
	_, _ = conn.Write(data)
}

// Each connection carries one JSON object. The client closes its write side
// before the server admits the request, so trailing input is always rejected.
func readSubtitlePassCommand(reader io.Reader) (subtitlePassRequest, error) {
	raw, err := io.ReadAll(io.LimitReader(reader, subtitlePassSocketRequest+1))
	if err != nil || len(raw) > subtitlePassSocketRequest {
		return subtitlePassRequest{}, errSubtitlePassInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return subtitlePassRequest{}, errSubtitlePassInvalid
	}
	var wire subtitlePassWireRequest
	fields := map[string]any{
		"action": &wire.Action, "id": &wire.ID, "per_kind": &wire.PerKind,
		"priority": &wire.Priority, "budget": &wire.Budget,
	}
	for d.More() {
		token, err := d.Token()
		name, ok := token.(string)
		dst, known := fields[name]
		if err != nil || !ok || !known {
			return subtitlePassRequest{}, errSubtitlePassInvalid
		}
		delete(fields, name) // no duplicate key
		var value json.RawMessage
		if err := d.Decode(&value); err != nil || bytes.Equal(value, []byte("null")) || json.Unmarshal(value, dst) != nil {
			return subtitlePassRequest{}, errSubtitlePassInvalid
		}
	}
	if last, err := d.Token(); err != nil || last != json.Delim('}') {
		return subtitlePassRequest{}, errSubtitlePassInvalid
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return subtitlePassRequest{}, errSubtitlePassInvalid
	}
	return wire.request()
}

func (w subtitlePassWireRequest) request() (subtitlePassRequest, error) {
	r := subtitlePassRequest{Action: w.Action, ID: w.ID, PerKind: w.PerKind, Budget: w.Budget}
	switch r.Action {
	case "status", subtitlePassDry, subtitlePassLocal, subtitlePassPeers, subtitlePassVerify, "pause", "resume", "stop":
	default:
		return r, errSubtitlePassInvalid
	}
	if r.Action == "status" && (r.ID != "" || r.PerKind != 0 || r.Budget != 0 || len(w.Priority) != 0) {
		return r, errSubtitlePassInvalid
	}
	if r.Action != "status" && r.Action != subtitlePassDry && r.ID == "" ||
		r.Action == subtitlePassPeers && r.Budget <= 0 ||
		r.Action != subtitlePassPeers && r.Budget != 0 ||
		r.PerKind < 0 || r.PerKind > subtitlePassItemLimit/2 ||
		r.Action != subtitlePassDry && r.PerKind != 0 ||
		len(w.Priority) > 0 && (r.Action != subtitlePassDry || r.PerKind == 0) ||
		len(w.Priority) > subtitlePassPriorityLimit {
		return r, errSubtitlePassInvalid
	}
	if r.ID != "" {
		id, err := hex.DecodeString(r.ID)
		if err != nil || len(id) != 16 || hex.EncodeToString(id) != r.ID {
			return r, errSubtitlePassInvalid
		}
	}
	seen := make(map[[32]byte]bool, len(w.Priority))
	for _, hexDigest := range w.Priority {
		var digest [32]byte
		if len(hexDigest) != hex.EncodedLen(len(digest)) {
			return r, errSubtitlePassInvalid
		}
		if _, err := hex.Decode(digest[:], []byte(hexDigest)); err != nil || digest == ([32]byte{}) || seen[digest] {
			return r, errSubtitlePassInvalid
		}
		seen[digest] = true
		r.Priority = append(r.Priority, digest)
	}
	return r, nil
}

func callSubtitlePass(dir string, req subtitlePassRequest) (subtitlePassStatus, error) {
	if len(req.Action) > 32 || len(req.ID) > 32 || len(req.Priority) > subtitlePassPriorityLimit {
		return subtitlePassStatus{}, errSubtitlePassInvalid
	}
	root, err := subtitlePassSocketDir(dir)
	if err != nil {
		return subtitlePassStatus{}, err
	}
	defer func() { _ = root.Close() }()
	node, err := statSubtitlePassSocket(root)
	if err != nil || node.Mode&0777 != 0600 {
		return subtitlePassStatus{}, errSubtitlePassUnavailable
	}
	c, err := net.DialTimeout("unix", subtitlePassSocketPath(root), subtitlePassSocketTimeout)
	if err != nil {
		return subtitlePassStatus{}, errSubtitlePassUnavailable
	}
	conn := c.(*net.UnixConn)
	defer func() { _ = conn.Close() }()
	if !subtitlePassSocketPeer(conn, uint32(os.Geteuid())) ||
		conn.SetDeadline(time.Now().Add(subtitlePassSocketTimeout)) != nil {
		return subtitlePassStatus{}, errSubtitlePassUnavailable
	}
	wire := subtitlePassWireRequest{Action: req.Action, ID: req.ID, PerKind: req.PerKind, Budget: req.Budget}
	for _, digest := range req.Priority {
		wire.Priority = append(wire.Priority, hex.EncodeToString(digest[:]))
	}
	if err := json.NewEncoder(conn).Encode(wire); err != nil || conn.CloseWrite() != nil {
		return subtitlePassStatus{}, errSubtitlePassUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(conn, subtitlePassSocketResponse+1))
	if err != nil || len(data) > subtitlePassSocketResponse {
		return subtitlePassStatus{}, errSubtitlePassUnavailable
	}
	var reply subtitlePassWireReply
	if err := json.Unmarshal(data, &reply); err != nil || reply.Error == "" && reply.Status.State == "" {
		return subtitlePassStatus{}, errSubtitlePassUnavailable
	}
	switch reply.Error {
	case "":
		return reply.Status, nil
	case "invalid":
		return reply.Status, errSubtitlePassInvalid
	case "conflict":
		return reply.Status, errSubtitlePassConflict
	default:
		return reply.Status, errSubtitlePassUnavailable
	}
}
