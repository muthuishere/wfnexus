//go:build !windows

package engine

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// readStepFile reads a file a step may have written — or replaced with a
// symlink to the server's secrets, or a fifo to hang the server — as the
// server: never through a symlink, never anything but a regular file, never
// more than max bytes. ok=false for anything else.
func readStepFile(p string, max int64) ([]byte, bool) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return nil, false
	}
	return b, true
}

// openNoFollow opens a file for reading without following a final symlink
// and without blocking on a fifo.
func openNoFollow(p string) (*os.File, error) {
	return os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// stepUserCanReach says whether the step user could open p (read, for a
// file; enter, for a directory) by its permission bits alone: every
// directory above it must let the step user through, and p itself must let
// it in. A path that cannot be read here is treated as reachable — the
// caller refuses rather than assumes.
func stepUserCanReach(p string, stepUID, stepGID int) bool {
	allows := func(fi os.FileInfo, bit os.FileMode) bool {
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return true
		}
		m := fi.Mode().Perm()
		switch {
		case int(st.Uid) == stepUID:
			return m&(bit<<6) != 0
		case int(st.Gid) == stepGID:
			return m&(bit<<3) != 0
		default:
			return m&bit != 0
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return true
	}
	// A path that does not exist yet is judged by the directories above it.
	if leaf, err := os.Stat(abs); err == nil {
		bit := os.FileMode(0o4) // read
		if leaf.IsDir() {
			bit = 0o1 // enter
		}
		if !allows(leaf, bit) {
			return false
		}
	}
	for dir := filepath.Dir(abs); ; dir = filepath.Dir(dir) {
		fi, err := os.Stat(dir)
		if err != nil {
			return true
		}
		if !allows(fi, 0o1) {
			return false
		}
		if dir == filepath.Dir(dir) {
			return true
		}
	}
}

// ownerOf is the uid owning p (not following a link).
func ownerOf(p string) (int, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return 0, err
	}
	if !fi.IsDir() {
		return 0, fmt.Errorf("%s is not a directory", p)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, fmt.Errorf("%s: no owner", p)
	}
	return int(st.Uid), nil
}

// uidHasProcesses says whether any live process has real uid uid.
func uidHasProcesses(uid int) bool {
	ents, _ := os.ReadDir("/proc")
	want := strconv.Itoa(uid)
	for _, e := range ents {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(filepath.Join("/proc", e.Name(), "status"))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "Uid:" && f[1] == want {
				return true
			}
		}
	}
	return false
}
