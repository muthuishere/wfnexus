//go:build windows

package engine

import (
	"errors"
	"io"
	"os"
)

// readStepFile on Windows: there is no step user there (an organization's
// steps are refused, stepuid.go), so only the regular-file and size rules
// apply.
func readStepFile(p string, max int64) ([]byte, bool) {
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, max))
	if err != nil {
		return nil, false
	}
	return b, true
}

// openNoFollow on Windows refuses a symlink by Lstat first.
func openNoFollow(p string) (*os.File, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	return os.Open(p)
}

// stepUserCanReach: there is no step user on Windows; always "yes", so an
// organization's step is refused.
func stepUserCanReach(string, int, int) bool { return true }

func ownerOf(string) (int, error) { return 0, errors.New("no run uids on Windows") }

func uidHasProcesses(int) bool { return true }
