//go:build linux

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func needRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root (it makes files owned by other uids): run it in a container")
	}
}

func fdOf(t *testing.T, dir string) int {
	t.Helper()
	fd, err := openDirPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	return fd
}

// The walk never follows a link: the openers refuse one, so a dir or file the
// run swaps for a symlink between the stat and the open is an error, not a read
// of whatever it points at.
func TestOpenersRefuseSymlinks(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(root, "dlink")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(root, "flink")); err != nil {
		t.Fatal(err)
	}
	fd := fdOf(t, root)
	if c, err := openDirAt(fd, "dlink"); err == nil {
		unix.Close(c)
		t.Errorf("openDirAt followed a symlink to a directory")
	}
	if c, err := openFileAt(fd, "flink"); err == nil {
		unix.Close(c)
		t.Errorf("openFileAt followed a symlink to a file")
	}
	if c, err := openDirPath(filepath.Join(root, "dlink")); err == nil {
		unix.Close(c)
		t.Errorf("openDirPath followed a symlink")
	}
	// the real ones open
	for _, f := range []func() (int, error){func() (int, error) { return openDirAt(fd, "real") }, func() (int, error) { return openFileAt(fd, "file") }} {
		c, err := f()
		if err != nil {
			t.Errorf("a real entry did not open: %v", err)
			continue
		}
		unix.Close(c)
	}
}

func snapTo(t *testing.T, src string, uid int) (dst string, s *snapshot) {
	t.Helper()
	dst = filepath.Join(pubTemp(t), "ro")
	if err := os.Mkdir(dst, 0o750); err != nil {
		t.Fatal(err)
	}
	s = &snapshot{uid: uid, gid: uid, chown: os.Geteuid() == 0, files: 1000, bytes: 1 << 40}
	if err := copyTree(fdOf(t, src), fdOf(t, dst), 0, s); err != nil {
		t.Fatal(err)
	}
	return dst, s
}

// pubTemp is a temp dir every uid may enter (t.TempDir is 0700 and would hide
// the copy from the uid that is supposed to read it).
func pubTemp(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "snap-")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(d, 0o755)
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func chownTree(t *testing.T, dir string, uid int) {
	t.Helper()
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil {
			_ = os.Lchown(p, uid, uid)
		}
		return nil
	})
}

// F2: a hard link to a file that is not the run's (root's 0600 secret) is the
// same inode: copying it would publish the secret under the run's permissions.
func TestSnapshotSkipsHardLinksAndForeignFiles(t *testing.T) {
	needRoot(t)
	base := t.TempDir()
	secret := filepath.Join(base, "secret")
	if err := os.WriteFile(secret, []byte("ROOT-ONLY-SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(base, "src")
	_ = os.MkdirAll(filepath.Join(src, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "ok.txt"), []byte("mine"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "twin1"), []byte("two names"), 0o644)
	if err := os.Link(filepath.Join(src, "twin1"), filepath.Join(src, "sub", "twin2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(secret, filepath.Join(src, "sub", "stolen")); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "foreign.txt"), []byte("owned by another run"), 0o644)
	chownTree(t, src, 20001)
	_ = os.Lchown(filepath.Join(src, "foreign.txt"), 20002, 20002)
	// the hard link shares root's inode: its owner is root, not 20001
	dst, s := snapTo(t, src, 20001)
	for rel, want := range map[string]bool{"ok.txt": true, "twin1": false, "sub/twin2": false, "sub/stolen": false, "foreign.txt": false} {
		_, err := os.Lstat(filepath.Join(dst, rel))
		if (err == nil) != want {
			t.Errorf("%s: present=%v, want %v", rel, err == nil, want)
		}
	}
	filepath.Walk(dst, func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte("ROOT-ONLY-SECRET")) {
				t.Errorf("the secret was copied to %s", p)
			}
		}
		return nil
	})
	if s.skipped != 4 {
		t.Errorf("skipped %d, want 4", s.skipped)
	}
}

// F1: the copy is root:<run gid>, 0750/0640, so the owner reads it and another
// run's uid does not.
func TestSnapshotIsPrivateToItsRun(t *testing.T) {
	needRoot(t)
	src := filepath.Join(t.TempDir(), "src")
	_ = os.MkdirAll(filepath.Join(src, "d"), 0o755)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("A"), 0o644)
	_ = os.WriteFile(filepath.Join(src, "d", "run.sh"), []byte("#!/bin/sh"), 0o755)
	chownTree(t, src, 20001)
	dst, _ := snapTo(t, src, 20001)
	// the top directory is made by snapshotRO (root:gid 0750); make it so here
	_ = os.Chown(dst, 0, 20001)
	_ = os.Chmod(dst, 0o750)
	for rel, mode := range map[string]os.FileMode{"a.txt": 0o640, "d": 0o750 | os.ModeDir, "d/run.sh": 0o750} {
		fi, err := os.Lstat(filepath.Join(dst, rel))
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		if fi.Mode() != mode || st.Uid != 0 || st.Gid != 20001 {
			t.Errorf("%s: mode %v owner %d:%d, want %v 0:20001", rel, fi.Mode(), st.Uid, st.Gid, mode)
		}
	}
	as := func(uid int, path string) error {
		c := exec.Command("/bin/cat", path)
		c.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(uid), NoSetGroups: false}}
		out, err := c.CombinedOutput()
		if err != nil {
			return &execErr{string(out)}
		}
		return nil
	}
	if err := as(20001, filepath.Join(dst, "a.txt")); err != nil {
		t.Errorf("the run's own uid cannot read its copy: %v", err)
	}
	if err := as(20002, filepath.Join(dst, "a.txt")); err == nil {
		t.Errorf("ANOTHER run's uid read this run's copy")
	}
	if err := as(10001, filepath.Join(dst, "a.txt")); err == nil {
		t.Errorf("the server's uid read the copy")
	}
}

type execErr struct{ s string }

func (e *execErr) Error() string { return strings.TrimSpace(e.s) }

// Lows: one file is bounded, a sparse file costs what it holds, a file that is
// too big is skipped.
func TestSnapshotBoundsAndSparseFiles(t *testing.T) {
	src := filepath.Join(t.TempDir(), "src")
	_ = os.MkdirAll(src, 0o755)
	mk := func(name string, size int64, at int64, data string) {
		f, err := os.Create(filepath.Join(src, name))
		if err != nil {
			t.Fatal(err)
		}
		if size > 0 {
			if err := f.Truncate(size); err != nil {
				t.Skipf("no sparse files here: %v", err)
			}
		}
		if data != "" {
			if _, err := f.WriteAt([]byte(data), at); err != nil {
				t.Fatal(err)
			}
		}
		f.Close()
	}
	mk("sparse", 512<<20, 300<<20, "DATA-IN-THE-MIDDLE")
	mk("huge", 2<<30, 0, "x")
	mk("small", 0, 0, "hello")
	if os.Geteuid() == 0 {
		chownTree(t, src, 20001)
	}
	uid := os.Geteuid()
	if uid == 0 {
		uid = 20001
	}
	dst, s := snapTo(t, src, uid)
	if _, err := os.Lstat(filepath.Join(dst, "huge")); err == nil {
		t.Errorf("a file over the per-file cap was copied")
	}
	if s.skipped != 1 {
		t.Errorf("skipped %d, want 1 (the huge one)", s.skipped)
	}
	fi, err := os.Stat(filepath.Join(dst, "sparse"))
	if err != nil || fi.Size() != 512<<20 {
		t.Fatalf("sparse copy: %v %v", fi, err)
	}
	if blocks := fi.Sys().(*syscall.Stat_t).Blocks * 512; blocks > 8<<20 {
		t.Errorf("a sparse file was copied dense: %d bytes allocated", blocks)
	}
	b := make([]byte, 18)
	f, _ := os.Open(filepath.Join(dst, "sparse"))
	defer f.Close()
	if _, err := f.ReadAt(b, 300<<20); err != nil || string(b) != "DATA-IN-THE-MIDDLE" {
		t.Errorf("data lost: %q %v", b, err)
	}
	if got, _ := os.ReadFile(filepath.Join(dst, "small")); string(got) != "hello" {
		t.Errorf("small file: %q", got)
	}
}
