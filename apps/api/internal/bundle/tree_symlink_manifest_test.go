package bundle

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The manifest is read BEFORE the walk, so the walk's symlink check never sees
// a symlinked manifest first: without its own Lstat, FromTree would read the
// outside file and fail on its CONTENT (a parse error), having read it. The
// outside file here is not JSON, so reading it is visible in the error.
func TestFromTreeDoesNotReadThroughASymlinkedManifest(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("this is not json: SERVER-SIDE-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, ManifestPath)); err != nil {
		t.Fatal(err)
	}
	_, err := FromTree(dir)
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("want a symlink refusal, got %v", err)
	}
	if strings.Contains(err.Error(), "SERVER-SIDE-SECRET") || strings.Contains(err.Error(), "invalid character") {
		t.Fatalf("the manifest was READ through the link: %v", err)
	}
}
