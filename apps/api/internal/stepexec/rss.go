package stepexec

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"syscall"
)

// ProcFS is what SumRSS needs of /proc, so the sum is a pure function over
// values and is tested on any OS. The helper passes the real one.
type ProcFS interface {
	// Pids lists the numeric entries of /proc.
	Pids() ([]int, error)
	// Status is /proc/<pid>/status.
	Status(pid int) ([]byte, error)
}

// SumRSS adds the resident memory (VmRSS, bytes) of every process whose REAL
// uid is uid. A process that exits between the listing and the read is gone
// and counts nothing (ENOENT or ESRCH); any other failure to read, and any status that does not
// parse, is an error — a measurement that could not be made is never "under
// the limit". A zombie or kernel thread has no VmRSS line and counts 0.
//
// RSS counts a page shared by several processes once per process, so
// Chromium's zygote-forked tree is over-counted: the limit is a ceiling on
// that sum, not on physical memory (docs/step-user.md has the numbers).
func SumRSS(proc ProcFS, uid int) (total int64, procs int, err error) {
	pids, err := proc.Pids()
	if err != nil {
		return 0, 0, fmt.Errorf("listing /proc: %w", err)
	}
	for _, pid := range pids {
		b, err := proc.Status(pid)
		if err != nil {
			// ESRCH: the process was reaped mid-read (Chromium reaps constantly).
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return 0, 0, fmt.Errorf("reading /proc/%d/status: %w", pid, err)
		}
		ruid, rss, err := parseStatus(b)
		if err != nil {
			return 0, 0, fmt.Errorf("/proc/%d/status: %w", pid, err)
		}
		if ruid != uid {
			continue
		}
		total += rss
		procs++
	}
	return total, procs, nil
}

// parseStatus reads the real uid and VmRSS (bytes, 0 when the process has no
// address space) out of a /proc/<pid>/status file.
func parseStatus(b []byte) (ruid int, rss int64, err error) {
	ruid = -1
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "Uid:":
			if ruid, err = strconv.Atoi(f[1]); err != nil || ruid < 0 {
				return 0, 0, fmt.Errorf("bad Uid line %q", line)
			}
		case "VmRSS:":
			kb, perr := strconv.ParseInt(f[1], 10, 64)
			if perr != nil || kb < 0 || len(f) != 3 || f[2] != "kB" {
				return 0, 0, fmt.Errorf("bad VmRSS line %q", line)
			}
			rss = kb << 10
		}
	}
	if ruid < 0 {
		return 0, 0, errors.New("no Uid line")
	}
	return ruid, rss, nil
}
