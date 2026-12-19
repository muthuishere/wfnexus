package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/muthuishere/wfnexus/apps/api/internal/runnerhome"
)

// `wfx worker stop` is THE way to stop a worker machine: it stops the local
// runner (its launchd job, then its own pid) and removes the worker from the
// pool on the server, so a runner that is somehow still alive is refused. Every
// step is safe to repeat.
//
// It never matches a process by name: the launchd job is booted out by label,
// and the pid is the one the runner wrote for itself, checked to still be a
// wfx-runner before it is signalled.

const defaultRunnerLabel = "com.muthuishere.wfx-runner"

// The seams the tests replace. Nothing else here reaches the machine.
var (
	stopGOOS    = runtime.GOOS
	stopWait    = 10 * time.Second
	launchctl   = func(args ...string) error { return exec.Command("launchctl", args...).Run() }
	pidIsRunner = func(pid int) bool {
		out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
		return err == nil && strings.Contains(filepath.Base(strings.TrimSpace(string(out))), "wfx-runner")
	}
)

type runnerReg struct {
	URL      string `json:"url"`
	WorkerID string `json:"workerId"`
	Name     string `json:"name"`
}

func workerStop(args []string) error {
	label := flagOf(args, "--label", or(os.Getenv("WFX_RUNNER_LABEL"), defaultRunnerLabel))
	var which string
	for i := 0; i < len(args); i++ {
		if args[i] == "--label" || args[i] == "--url" {
			i++
		} else if !strings.HasPrefix(args[i], "-") {
			which = args[i]
		}
	}

	var reg runnerReg
	if b, err := os.ReadFile(runnerhome.ConfigPath()); err == nil {
		if err := json.Unmarshal(b, &reg); err != nil {
			return fmt.Errorf("%s is not readable: %w", runnerhome.ConfigPath(), err)
		}
	}
	var localErr error
	if which == "" || which == reg.WorkerID || which == reg.Name {
		which = or(which, reg.WorkerID)
		localErr = stopLocalRunner(label)
	} else {
		fmt.Printf("  local:  %s is not this machine's worker; this machine's runner is left running\n", which)
	}
	remoteErr := removeWorkerOnServer(which, reg.URL, flagOf(args, "--url", ""))

	if localErr != nil {
		return fmt.Errorf("the local runner is still running: %w (the server side was handled above; run the command again once it is stopped)", localErr)
	}
	if remoteErr != nil {
		return fmt.Errorf("the local runner is stopped, but the worker is still in the pool: %w\n  sign in (`wfx login`) and run `wfx worker stop` again — it is safe to repeat", remoteErr)
	}
	return nil
}

func stopLocalRunner(label string) error {
	var stopErr error
	if stopGOOS == "darwin" {
		domain := "gui/" + strconv.Itoa(os.Getuid()) + "/" + label
		_, plistErr := os.Stat(filepath.Join(userHome(), "Library", "LaunchAgents", label+".plist"))
		loaded := launchctl("print", domain) == nil
		switch {
		case loaded:
			// disable first: a loaded KeepAlive job would otherwise come back,
			// and a plist left enabled would start the runner again at login.
			_ = launchctl("disable", domain)
			if err := launchctl("bootout", domain); err != nil {
				stopErr = fmt.Errorf("launchctl bootout %s: %w", domain, err)
			} else {
				fmt.Printf("  local:  launchd job %s stopped and disabled (launchctl enable %s to allow it again)\n", label, domain)
			}
		case plistErr == nil:
			_ = launchctl("disable", domain)
			fmt.Printf("  local:  launchd job %s was not running; disabled so it cannot start at login\n", label)
		default:
			fmt.Printf("  local:  no launchd job %s\n", label)
		}
	}

	raw, err := os.ReadFile(runnerhome.PidPath())
	if err != nil {
		fmt.Println("  local:  no runner pid recorded — nothing else to stop")
		return stopErr
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	switch {
	case !processAlive(pid):
		fmt.Printf("  local:  recorded runner pid %d is not running\n", pid)
	case !pidIsRunner(pid):
		fmt.Printf("  local:  pid %d is alive but is not a wfx-runner (the pid file is stale); left alone\n", pid)
	default:
		killProcess(pid)
		deadline := time.Now().Add(stopWait)
		for processAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if processAlive(pid) {
			return errors.Join(stopErr, fmt.Errorf("runner pid %d did not exit within %s of SIGTERM", pid, stopWait))
		}
		fmt.Printf("  local:  runner pid %d stopped\n", pid)
	}
	if !processAlive(pid) {
		_ = os.Remove(runnerhome.PidPath())
	}
	return stopErr
}

func userHome() string {
	h, _ := os.UserHomeDir()
	return h
}

func removeWorkerOnServer(which, runnerURL, urlFlag string) error {
	if which == "" {
		fmt.Println("  server: no worker id — this machine has no saved registration; give one: wfx worker stop <id|name>")
		return nil
	}
	target, err := workerStopTarget(runnerURL, urlFlag)
	if err != nil {
		return err
	}
	var pool poolView
	if err := callWith(target, "GET", "/api/workers", nil, &pool); err != nil {
		return err
	}
	var hit *workerRow
	for i, w := range pool.Workers {
		if w.ID == which {
			hit = &pool.Workers[i]
			break
		}
	}
	if hit == nil {
		var named []*workerRow
		for i, w := range pool.Workers {
			if w.Name == which {
				named = append(named, &pool.Workers[i])
			}
		}
		if len(named) > 1 {
			return fmt.Errorf("%d workers are named %q on %s; give the id (wfx workers)", len(named), which, target.url)
		}
		if len(named) == 1 {
			hit = named[0]
		}
	}
	if hit == nil {
		fmt.Printf("  server: %s is not in the pool on %s (already removed; --url picks another server)\n", which, target.url)
		return nil
	}
	if err := callWith(target, "DELETE", "/api/workers/"+url.PathEscape(hit.ID), nil, nil); err != nil {
		return err
	}
	fmt.Printf("  server: %s (%s) removed from the pool on %s — it can no longer claim work\n", hit.Name, hit.ID, target.url)
	return nil
}

// workerStopTarget is the server the runner joined: the context for its saved
// URL when there is one, else whatever `wfx` would talk to.
func workerStopTarget(runnerURL, urlFlag string) (resolved, error) {
	if urlFlag != "" {
		return resolveContext(urlFlag)
	}
	if runnerURL != "" {
		if c, err := loadContexts(); err == nil {
			if _, ok := c.Contexts[hostKey(runnerURL)]; ok {
				return resolveContext(runnerURL)
			}
		}
	}
	return resolveContext("")
}
