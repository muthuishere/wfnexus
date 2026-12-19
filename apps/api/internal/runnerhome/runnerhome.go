// Package runnerhome is where a wfx-runner keeps its state on this machine. The
// runner writes there and `wfx worker stop` reads from there, so the two cannot
// disagree about the directory.
package runnerhome

import (
	"os"
	"path/filepath"
)

// Dir is WFX_RUNNER_HOME, else ~/.wfx-runner.
func Dir() string {
	if v := os.Getenv("WFX_RUNNER_HOME"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".wfx-runner"
	}
	return filepath.Join(home, ".wfx-runner")
}

// ConfigPath is the saved registration: server, worker id, name, labels, token.
func ConfigPath() string { return filepath.Join(Dir(), "config.json") }

// PidPath holds the pid of the `wfx-runner run` loop that is running, so it can
// be stopped by that pid and not by a name match.
func PidPath() string { return filepath.Join(Dir(), "runner.pid") }
