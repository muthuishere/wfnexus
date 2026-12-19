package remoteuse

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// With a guard set (a hosted server), a refused remote never reaches git, and
// the environment the guard returns is the one git runs with.
func TestGuardRunsBeforeGitAndItsEnvIsGitsEnv(t *testing.T) {
	r := New(nil, t.TempDir())
	var asked []string
	r.SetGuard(func(ctx context.Context, remote string) ([]string, error) {
		asked = append(asked, remote)
		if strings.Contains(remote, "internal") {
			return nil, errors.New("refused: not a public https URL")
		}
		return []string{"GIT_ALLOW_PROTOCOL=https", "HTTPS_PROXY=http://127.0.0.1:1"}, nil
	})
	_, dir, cleanup, err := r.fetch(context.Background(), workflow.Ref{Raw: "x@v1", Remote: "https://internal.test/o/r.git", Ref: "v1"})
	defer cleanup()
	if err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("an internal remote was fetched: %v", err)
	}
	if _, serr := os.Stat(dir); serr == nil && dir != "" {
		t.Errorf("a checkout was made for a refused remote")
	}
	// a permitted remote: git runs with the proxy variable, so with the proxy
	// pointing at a closed port the fetch fails there, not by reaching the host
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	_, _, cleanup2, err := r.fetch(context.Background(), workflow.Ref{Raw: "x@v1", Remote: "https://public.test/o/r.git", Ref: "v1"})
	defer cleanup2()
	if err == nil {
		t.Errorf("a fetch through a dead proxy cannot succeed")
	}
	if len(asked) != 2 {
		t.Errorf("guard asked %d times, want 2", len(asked))
	}
}
