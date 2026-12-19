package stepexec

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"syscall"
	"testing"
)

type fakeProc map[int]string

func (f fakeProc) Pids() ([]int, error) {
	var pids []int
	for p := range f {
		pids = append(pids, p)
	}
	return pids, nil
}

func (f fakeProc) Status(pid int) ([]byte, error) {
	if s, ok := f[pid]; ok {
		if s == "gone" {
			return nil, &fs.PathError{Op: "open", Path: "status", Err: fs.ErrNotExist}
		}
		if s == "reaped" { // the process was reaped between the listing and the read
			return nil, &fs.PathError{Op: "read", Path: "status", Err: syscall.ESRCH}
		}
		if s == "denied" {
			return nil, &fs.PathError{Op: "open", Path: "status", Err: fs.ErrPermission}
		}
		return []byte(s), nil
	}
	return nil, fs.ErrNotExist
}

func status(uid int, vmrss string) string {
	s := fmt.Sprintf("Name:\tx\nUid:\t%d\t%d\t%d\t%d\n", uid, uid, uid, uid)
	if vmrss != "" {
		s += "VmRSS:\t" + vmrss + "\n"
	}
	return s + "Threads:\t1\n"
}

func TestSumRSSAddsOnlyTheRunUIDsProcesses(t *testing.T) {
	proc := fakeProc{
		1: status(0, "100 kB"),
		2: status(20001, "1024 kB"),
		3: status(20001, "2048 kB"),
		4: status(20002, "999999 kB"), // a neighbour run
		5: status(20001, ""),          // a zombie: no VmRSS
	}
	total, n, err := SumRSS(proc, 20001)
	if err != nil || total != 3072<<10 || n != 3 {
		t.Fatalf("total=%d procs=%d err=%v", total, n, err)
	}
}

func TestSumRSSSkipsAProcessThatExitedMidScan(t *testing.T) {
	total, n, err := SumRSS(fakeProc{2: status(20001, "8 kB"), 3: "gone"}, 20001)
	if err != nil || total != 8<<10 || n != 1 {
		t.Fatalf("total=%d procs=%d err=%v", total, n, err)
	}
}

// Chromium reaps children constantly: a read that fails with ESRCH is a process
// that exited, not a measurement failure (it would kill the step with exit 238).
func TestSumRSSSkipsAProcessReapedMidRead(t *testing.T) {
	total, n, err := SumRSS(fakeProc{2: status(20001, "8 kB"), 3: "reaped"}, 20001)
	if err != nil || total != 8<<10 || n != 1 {
		t.Fatalf("total=%d procs=%d err=%v", total, n, err)
	}
}

// A measurement that cannot be made is an error, never a smaller number.
func TestSumRSSFailsClosed(t *testing.T) {
	for name, proc := range map[string]fakeProc{
		"unreadable":    {2: status(20001, "8 kB"), 3: "denied"},
		"no uid":        {2: "Name:\tx\nVmRSS:\t8 kB\n"},
		"bad uid":       {2: "Uid:\tabc\nVmRSS:\t8 kB\n"},
		"bad vmrss":     {2: status(20001, "lots kB")},
		"no unit":       {2: status(20001, "8")},
		"wrong unit":    {2: status(20001, "8 MB")},
		"negative":      {2: status(20001, "-8 kB")},
		"empty status":  {2: ""},
		"unreadable up": {2: "denied"},
	} {
		if total, _, err := SumRSS(proc, 20001); err == nil {
			t.Errorf("%s: want an error, got total %d", name, total)
		}
	}
}

type failingList struct{ fakeProc }

func (failingList) Pids() ([]int, error) { return nil, errors.New("no /proc") }

func TestSumRSSFailsWhenProcCannotBeListed(t *testing.T) {
	if _, _, err := SumRSS(failingList{}, 20001); err == nil || !strings.Contains(err.Error(), "listing /proc") {
		t.Fatalf("%v", err)
	}
}

func TestParseRSS(t *testing.T) {
	r, err := Parse([]string{"--uid", "20001", "--rss", "--limit", "2147483648"})
	if err != nil || !r.RSS || r.Limit != 2147483648 || r.UID != 20001 {
		t.Fatalf("rss: %+v %v", r, err)
	}
	r, err = Parse([]string{"--uid", "20001", "--rss"})
	if err != nil || !r.RSS || r.Limit != 0 {
		t.Fatalf("rss without a limit only measures: %+v %v", r, err)
	}
	for _, bad := range [][]string{
		{"--uid", "20001", "--rss", "--du", "r"},
		{"--uid", "20001", "--rss", "--kill"},
		{"--uid", "20001", "--rss", "--workdir", "/w"},
		{"--uid", "20001", "--rss", "--rlimit-as", "4294967296"},
		{"--uid", "20001", "--rss", "--limit", "0"},
		{"--rss"}, // a uid is required
	} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
}
