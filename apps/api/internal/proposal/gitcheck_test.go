package proposal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/gitx"
)

// The proposal flow runs git on a project's checkout and PUSHES with the
// operator's credentials: a checkout whose own config names a filter (or any
// program git would run) is refused before git is started at all, and the -c
// set and --no-ext-diff/--no-textconv apply to the rest.
func TestProposalGitRefusesARepoWhoseConfigNamesAProgram(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[filter \"x\"]\n\tclean = /evil\n"), 0o644)
	var ran [][]string
	old := Run
	Run = func(ctx context.Context, d, name string, args ...string) (string, error) {
		ran = append(ran, append([]string{name}, args...))
		return "", nil
	}
	defer func() { Run = old }()
	if _, err := git(context.Background(), dir, "add", "-A"); !errors.Is(err, gitx.ErrUntrustedRepo) {
		t.Fatalf("want ErrUntrustedRepo, got %v", err)
	}
	if len(ran) != 0 {
		t.Fatalf("git was started on a refused repository: %v", ran)
	}
	// an ordinary directory goes through, with the hardening -c set and the
	// diff flags in front
	ok := t.TempDir()
	if _, err := git(context.Background(), ok, "diff", "HEAD~1"); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 1 || ran[0][0] != "git" {
		t.Fatalf("ran = %v", ran)
	}
	want := gitx.Args("diff", "HEAD~1")
	got := ran[0][1:]
	if len(got) != len(want) {
		t.Fatalf("args = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("args = %v, want %v", got, want)
		}
	}
}
