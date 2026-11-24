//go:build !windows

package engine

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestReadStepFileNeverFollowsALinkOrBlocks(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	_ = os.WriteFile(secret, []byte("s3cret"), 0o600)
	link := filepath.Join(dir, "summary.md")
	_ = os.Symlink(secret, link)
	if b, ok := readStepFile(link, 100); ok || len(b) > 0 {
		t.Fatalf("followed a symlink: %q", b)
	}
	fifo := filepath.Join(dir, "outcome")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool)
	go func() { _, ok := readStepFile(fifo, 100); done <- ok }()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("read a fifo")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a fifo hung the server")
	}
	if b, ok := readStepFile(secret, 3); !ok || string(b) != "s3c" {
		t.Fatalf("a regular file, capped: %q %v", b, ok)
	}
	if got := readCapped(link, 100, nil); got != "" {
		t.Fatalf("readCapped followed a link: %q", got)
	}
}

func TestStepUserCanReach(t *testing.T) {
	dir := t.TempDir()
	private := filepath.Join(dir, "private")
	_ = os.Mkdir(private, 0o700)
	key := filepath.Join(private, "secret.key")
	_ = os.WriteFile(key, []byte("k"), 0o644)
	if stepUserCanReach(key, 10002, 10002) {
		t.Error("a file under a 0700 dir is reachable")
	}
	open := filepath.Join(dir, "open")
	_ = os.Mkdir(open, 0o755)
	_ = os.Chmod(open, 0o755)
	k2 := filepath.Join(open, "k")
	_ = os.WriteFile(k2, []byte("k"), 0o644)
	_ = os.Chmod(k2, 0o644)
	// t.TempDir's own parents decide too; only assert when they are open
	if stepUserCanReach(open, 10002, 10002) && !stepUserCanReach(k2, 10002, 10002) {
		t.Error("a 0644 file in an open dir is not reachable")
	}
	_ = os.Chmod(k2, 0o600)
	if stepUserCanReach(k2, 10002, 10002) {
		t.Error("a 0600 file is reachable")
	}
	if stepUserCanReach(filepath.Join(private, "not-yet"), 10002, 10002) {
		t.Error("a path not made yet under a 0700 dir is reachable")
	}
}
