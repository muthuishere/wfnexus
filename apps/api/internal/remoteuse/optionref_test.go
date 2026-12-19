package remoteuse

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/muthuishere/wfnexus/apps/api/internal/workflow"
)

// A remote `use:` ref is the workflow author's word. One that looks like an option
// (--upload-pack=<program>) must be an error and must not run anything; the
// same repository with a real tag resolves (the twin, so the refusal is not a
// broken fixture).
func TestARefThatLooksLikeAnOptionRunsNothing(t *testing.T) {
	remote, tag := publishToBareRepo(t)
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	evil := filepath.Join(dir, "evil.sh")
	if err := os.WriteFile(evil, []byte("#!/bin/sh\necho \"$@\" >> "+marker+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	r, _ := newResolver(t, t.TempDir(), t.TempDir())
	for _, bad := range []string{"--upload-pack=" + evil, "-u" + evil, "--exec=" + evil} {
		if _, _, err := r.ResolveRemoteUse(workflow.Ref{Raw: "acme/workflows@" + bad, Remote: remote, Ref: bad}); err == nil {
			t.Errorf("ref %q resolved", bad)
		}
	}
	if _, _, err := r.ResolveRemoteUse(workflow.Ref{Raw: "acme/workflows@x", Remote: "--upload-pack=" + evil, Ref: tag}); err == nil {
		t.Error("a remote that looks like an option resolved")
	}
	if b, err := os.ReadFile(marker); err == nil {
		t.Fatalf("a program named by a ref ran: %s", b)
	}
	if _, _, err := r.ResolveRemoteUse(workflow.Ref{Raw: "acme/workflows@" + tag, Remote: remote, Ref: tag}); err != nil {
		t.Fatalf("the same repository with a real tag: %v", err)
	}
}
