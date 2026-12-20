package main

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVersionWithoutConfiguration(t *testing.T) {
	t.Setenv("DASHBOARD_PASSWORD_FILE", "")
	var out bytes.Buffer
	if err := run(t.Context(), []string{"--version"}, &out); err != nil {
		t.Fatal(err)
	}
	version, err := os.ReadFile("VERSION")
	if err != nil || len(version) == 0 || !bytes.Equal(out.Bytes(), version) {
		t.Error("version should match VERSION including final newline")
	}
	if err := run(t.Context(), []string{"--unknown"}, &out); err == nil {
		t.Error("unexpected argument accepted")
	}
}

func TestStartup(t *testing.T) {
	resetSources(t)
	t.Setenv("DASHBOARD_LISTEN", "")
	if address() != "127.0.0.1:8091" {
		t.Error("expected default loopback address")
	}
	t.Setenv("DASHBOARD_LISTEN", "127.0.0.1:0")
	if address() != "127.0.0.1:0" {
		t.Error("explicit address ignored")
	}
	file := filepath.Join(t.TempDir(), "synthetic")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, path := range []string{"", file} {
		t.Setenv("DASHBOARD_PASSWORD_FILE", path)
		if err := run(ctx, nil, nil); err == nil || strings.Contains(err.Error(), "synthetic") {
			t.Error("missing secret must fail without exposing the path")
		}
	}
	for _, data := range []string{"", "\n", "   ", "a\nb", "a\n\r\n", "a\x00b", "a\r", "a\xff"} {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := run(ctx, nil, nil); err == nil {
			t.Error("expected startup to reject malformed secret")
		}
	}
	for _, ending := range []string{"", "\n", "\r\n"} {
		if err := os.WriteFile(file, []byte(sample+ending), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := readPassword(); err != nil || got != sample {
			t.Error("expected single line password")
		}
	}
	if err := run(ctx, nil, nil); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	t.Setenv("DASHBOARD_LISTEN", "bad-address")
	if err := run(ctx, nil, nil); err == nil || strings.Contains(err.Error(), "bad-address") {
		t.Error("invalid listener must fail without exposing configuration")
	}
}

func TestLoopbackAndShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, listener, newServer(sample, routes())) }()
	client := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/version", 200},
		{"OPTIONS", "*", 405},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, "http://"+listener.Addr().String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.URL.Path = tc.path
		req.SetBasicAuth("viewer", sample)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s status = %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listener did not shut down")
	}
}
