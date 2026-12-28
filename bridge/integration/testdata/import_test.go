// Mounted only in the disposable e2e-seeder build. The normal seeder's
// random stream is not a video an application can inspect and import.
package main

import (
	"bytes"
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestImportSeed(t *testing.T) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	paths, err := filepath.Glob("/input/*.mkv")
	if err != nil || len(paths) != 1 {
		t.Fatal("expected one fixture")
	}
	dir := t.TempDir()
	data, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filepath.Base(paths[0]))
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	mi, err := buildMetaInfo(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := mi.UnmarshalInfo()
	if err != nil || info.Private == nil || !*info.Private || mi.Announce != announce || len(mi.AnnounceList) != 0 {
		t.Fatal("expected a private fixture with one internal tracker")
	}
	ip, err := ownIPv4()
	if err != nil {
		t.Fatal(err)
	}
	hash := mi.HashInfoBytes().HexString()
	stopTracker := startTracker(6969, announceHandler(ip, 51413, map[string]bool{hash: true}))
	defer stopTracker()
	client, err := newClient(dir, 51413)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	tr, err := client.AddTorrent(mi)
	if err != nil {
		t.Fatal(err)
	}
	tr.VerifyData()
	if err := waitComplete(ctx, tr, 60*time.Second); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := mi.Write(&buf); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic("/output/private.torrent", buf.String()); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
}
