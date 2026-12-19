package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muthuishere/wfnexus/apps/api/internal/runnerhome"
)

const (
	thisWorker  = "6d7d422e-834b-4d94-98f8-9eda28a6878f"
	otherWorker = "11111111-2222-3333-4444-555555555555"
)

type stopFixture struct {
	t        *testing.T
	mu       sync.Mutex
	pool     []workerRow
	deletes  []string
	failDel  bool
	launched [][]string
	loaded   bool
	home     string
}

// newStopFixture is a runner home with a saved registration, a fake server
// holding two workers (this machine's and another), and a launchctl that records
// every call. Nothing touches the real launchd, processes, or network.
func newStopFixture(t *testing.T) *stopFixture {
	t.Helper()
	tempContexts(t)
	f := &stopFixture{t: t, loaded: true, home: t.TempDir(),
		pool: []workerRow{{ID: thisWorker, Name: "this-mac", Labels: []string{"mac"}}, {ID: otherWorker, Name: "other", Labels: []string{"mac"}}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/workers":
			_ = json.NewEncoder(w).Encode(poolView{Workers: f.pool})
		case r.Method == "DELETE" && strings.HasPrefix(r.URL.Path, "/api/workers/"):
			if f.failDel {
				w.WriteHeader(500)
				_, _ = w.Write([]byte(`{"error":"boom"}`))
				return
			}
			id := strings.TrimPrefix(r.URL.Path, "/api/workers/")
			f.deletes = append(f.deletes, id)
			var keep []workerRow
			for _, wr := range f.pool {
				if wr.ID != id {
					keep = append(keep, wr)
				}
			}
			f.pool = keep
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WFX_API", srv.URL)
	t.Setenv("WFX_API_TOKEN", "")
	t.Setenv("WFX_RUNNER_HOME", filepath.Join(f.home, "runner"))
	t.Setenv("WFX_RUNNER_LABEL", "")
	t.Setenv("HOME", f.home)

	f.writeConfig(srv.URL, thisWorker)

	oldGOOS, oldL, oldPID, oldWait := stopGOOS, launchctl, pidIsRunner, stopWait
	t.Cleanup(func() { stopGOOS, launchctl, pidIsRunner, stopWait = oldGOOS, oldL, oldPID, oldWait })
	stopGOOS, stopWait = "darwin", 3*time.Second
	pidIsRunner = func(int) bool { return true }
	launchctl = func(args ...string) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.launched = append(f.launched, args)
		if args[0] == "print" && !f.loaded {
			return errors.New("not loaded")
		}
		if args[0] == "bootout" {
			f.loaded = false
		}
		return nil
	}
	return f
}

func (f *stopFixture) writeConfig(url, id string) {
	if err := os.MkdirAll(runnerhome.Dir(), 0o700); err != nil {
		f.t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]string{"url": url, "workerId": id, "name": "this-mac", "token": "wfx_workertoken"})
	if err := os.WriteFile(runnerhome.ConfigPath(), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// runner starts a real child process, records its pid as the runner's, and
// reaps it, as the launchd job or the shell would, so "dead" is observable.
func (f *stopFixture) runner() *exec.Cmd {
	f.t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	go func() { _ = cmd.Wait() }()
	f.t.Cleanup(func() { _ = cmd.Process.Kill() })
	if err := os.WriteFile(runnerhome.PidPath(), []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return cmd
}

func (f *stopFixture) labels() (calls []string) {
	for _, a := range f.launched {
		calls = append(calls, strings.Join(a, " "))
	}
	return
}

func TestWorkerStopStopsTheRunnerAndRemovesItFromThePool(t *testing.T) {
	f := newStopFixture(t)
	cmd := f.runner()

	if err := workers([]string{"stop"}); err != nil {
		t.Fatal(err)
	}

	if processAlive(cmd.Process.Pid) {
		t.Fatal("the recorded runner pid is still alive")
	}
	if _, err := os.Stat(runnerhome.PidPath()); !os.IsNotExist(err) {
		t.Fatalf("the pid file was left behind: %v", err)
	}
	domain := "gui/" + strconv.Itoa(os.Getuid()) + "/" + defaultRunnerLabel
	got := f.labels()
	if !contains(got, "bootout "+domain) {
		t.Fatalf("launchd job not booted out by OUR label; calls: %v", got)
	}
	for _, c := range got {
		if !strings.HasSuffix(c, domain) {
			t.Fatalf("launchctl touched something that is not our label: %q", c)
		}
	}
	if len(f.deletes) != 1 || f.deletes[0] != thisWorker {
		t.Fatalf("the worker must be removed server-side, and only it; deletes: %v", f.deletes)
	}
	if len(f.pool) != 1 || f.pool[0].ID != otherWorker {
		t.Fatalf("another worker was disturbed: %+v", f.pool)
	}
}

func TestWorkerStopIsIdempotent(t *testing.T) {
	f := newStopFixture(t)
	f.runner()
	if err := workers([]string{"stop"}); err != nil {
		t.Fatal(err)
	}
	f.launched, f.deletes = nil, nil

	if err := workers([]string{"stop"}); err != nil {
		t.Fatalf("a second stop must succeed: %v", err)
	}
	for _, c := range f.labels() {
		if strings.HasPrefix(c, "bootout") {
			t.Fatalf("booted out a job that was not loaded: %v", f.labels())
		}
	}
	if len(f.deletes) != 0 || len(f.pool) != 1 {
		t.Fatalf("nothing was left to remove; deletes %v pool %+v", f.deletes, f.pool)
	}
}

func TestWorkerStopWithNothingRunningAndNothingJoined(t *testing.T) {
	f := newStopFixture(t)
	f.loaded = false
	if err := os.Remove(runnerhome.ConfigPath()); err != nil {
		t.Fatal(err)
	}
	if err := workers([]string{"stop"}); err != nil {
		t.Fatalf("stopping an unjoined machine is not an error: %v", err)
	}
	if len(f.deletes) != 0 {
		t.Fatalf("removed something with no id given: %v", f.deletes)
	}
}

func TestWorkerStopNeverSignalsAPidThatIsNotTheRunner(t *testing.T) {
	f := newStopFixture(t)
	cmd := f.runner()
	pidIsRunner = func(int) bool { return false }

	if err := workers([]string{"stop"}); err != nil {
		t.Fatal(err)
	}
	if !processAlive(cmd.Process.Pid) {
		t.Fatal("killed a process that is not a wfx-runner (a reused pid)")
	}
	if len(f.deletes) != 1 {
		t.Fatalf("the server side must still be done: %v", f.deletes)
	}
}

func TestWorkerStopReportsAServerFailureAndStaysSafeToRepeat(t *testing.T) {
	f := newStopFixture(t)
	cmd := f.runner()
	f.failDel = true

	err := workers([]string{"stop"})
	if err == nil || !strings.Contains(err.Error(), "still in the pool") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("want a clear 'still in the pool' error, got %v", err)
	}
	if processAlive(cmd.Process.Pid) {
		t.Fatal("the local runner must be stopped even when the server call fails")
	}

	f.failDel = false
	if err := workers([]string{"stop"}); err != nil {
		t.Fatal(err)
	}
	if len(f.deletes) != 1 || f.deletes[0] != thisWorker {
		t.Fatalf("the retry must remove the worker: %v", f.deletes)
	}
}

func TestWorkerStopReportsALocalRunnerThatWillNotDie(t *testing.T) {
	f := newStopFixture(t)
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command("sh", "-c", "trap '' TERM; : > "+ready+"; while :; do sleep 1; done")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	go func() { _ = cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	_ = os.WriteFile(runnerhome.PidPath(), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)
	stopWait = 300 * time.Millisecond

	err := workers([]string{"stop"})
	if err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("want 'still running', got %v", err)
	}
	if len(f.deletes) != 1 {
		t.Fatalf("the worker must still be removed server-side: %v", f.deletes)
	}
}

func TestWorkerStopOfAnotherMachinesWorkerLeavesThisRunnerAlone(t *testing.T) {
	f := newStopFixture(t)
	cmd := f.runner()
	if err := workers([]string{"stop", otherWorker}); err != nil {
		t.Fatal(err)
	}
	if !processAlive(cmd.Process.Pid) {
		t.Fatal("stopped this machine's runner when another worker was named")
	}
	if len(f.launched) != 0 {
		t.Fatalf("launchctl touched: %v", f.labels())
	}
	if len(f.deletes) != 1 || f.deletes[0] != otherWorker {
		t.Fatalf("deletes: %v", f.deletes)
	}
}

func TestWorkerStopByNameOrIDNeedsNoRegistration(t *testing.T) {
	f := newStopFixture(t)
	if err := os.Remove(runnerhome.ConfigPath()); err != nil {
		t.Fatal(err)
	}
	f.loaded = false
	if err := workers([]string{"stop", "other"}); err != nil {
		t.Fatal(err)
	}
	if len(f.deletes) != 1 || f.deletes[0] != otherWorker {
		t.Fatalf("deletes: %v", f.deletes)
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if strings.HasSuffix(s, want) || s == want {
			return true
		}
	}
	return false
}
