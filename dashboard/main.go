package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

//go:embed VERSION
var buildVersion string

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 1 && args[0] == "--version" {
		_, err := io.WriteString(out, buildVersion)
		return err
	}
	if len(args) != 0 {
		return errors.New("usage: flodni-dashboard [--version]")
	}
	password, err := readPassword()
	if err != nil {
		return err
	}
	mux := routes()
	if err := registerSources(mux, password); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", address())
	if err != nil {
		return errors.New("cannot bind DASHBOARD_LISTEN")
	}
	return serve(ctx, listener, newServer(password, mux))
}

func address() string {
	if addr := os.Getenv("DASHBOARD_LISTEN"); addr != "" {
		return addr
	}
	return "127.0.0.1:8091"
}

func readPassword() (string, error) {
	data, err := os.ReadFile(os.Getenv("DASHBOARD_PASSWORD_FILE"))
	if err != nil {
		return "", errors.New("DASHBOARD_PASSWORD_FILE must name a readable file")
	}
	password, newline := strings.CutSuffix(string(data), "\n")
	if newline {
		password = strings.TrimSuffix(password, "\r")
	}
	if strings.TrimSpace(password) == "" || !utf8.ValidString(password) ||
		strings.IndexFunc(password, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return "", errors.New("DASHBOARD_PASSWORD_FILE requires one nonblank printable line")
	}
	return password, nil
}

func serve(ctx context.Context, listener net.Listener, handler http.Handler) error {
	srv := &http.Server{
		Handler:                      handler,
		ReadHeaderTimeout:            5 * time.Second,
		ReadTimeout:                  10 * time.Second,
		WriteTimeout:                 15 * time.Second,
		IdleTimeout:                  60 * time.Second,
		DisableGeneralOptionsHandler: true,
		// The default logger can include untrusted request or panic details.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	select {
	case <-done:
		return errors.New("dashboard HTTP server stopped unexpectedly")
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdown); err != nil {
			return fmt.Errorf("dashboard shutdown: %w", err)
		}
		if !errors.Is(<-done, http.ErrServerClosed) {
			return errors.New("dashboard HTTP server failed")
		}
		return nil
	}
}
