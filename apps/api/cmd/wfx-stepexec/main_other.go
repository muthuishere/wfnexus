//go:build !linux

// wfx-stepexec exists only on Linux: it is the server image's setuid helper
// (see main_linux.go). Anywhere else it refuses, so a server there refuses
// organization steps rather than running them as itself.
package main

import (
	"fmt"
	"os"

	"github.com/muthuishere/wfnexus/apps/api/internal/stepexec"
)

func main() {
	fmt.Fprintln(os.Stderr, "wfx-stepexec: only supported on Linux")
	os.Exit(stepexec.ExitNotSetuid)
}
