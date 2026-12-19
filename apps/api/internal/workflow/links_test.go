package workflow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const linkedFlow = "name: %s\nsteps:\n  - id: s\n    run: echo hi\n"

func writeFlow(t *testing.T, path, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(linkedFlow, "%s", name, 1)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func link(t *testing.T, target, at string) {
	t.Helper()
	if err := os.Symlink(target, at); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
}

// loadWith loads one source and returns what loaded and what was skipped.
func loadWith(t *testing.T, src Source) (map[string]*Definition, []Skip) {
	t.Helper()
	defs, skips, err := LoadSources([]Source{src}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return defs, skips
}

func skipFor(skips []Skip, substr string) *Skip {
	for i := range skips {
		if strings.Contains(skips[i].Location, substr) {
			return &skips[i]
		}
	}
	return nil
}

// A workflow file that is a link to a file outside the source is not read.
func TestASymlinkedWorkflowFileLeavingTheSourceIsSkipped(t *testing.T) {
	outside := t.TempDir()
	writeFlow(t, filepath.Join(outside, "secret.yaml"), "stolen")
	dir := t.TempDir()
	writeFlow(t, filepath.Join(dir, "own.yaml"), "own")
	link(t, filepath.Join(outside, "secret.yaml"), filepath.Join(dir, "leak.yaml"))

	defs, skips := loadWith(t, Source{Name: "proj", Dir: dir})
	if defs["proj/stolen"] != nil {
		t.Fatal("a workflow outside the source was loaded through a link")
	}
	if defs["proj/own"] == nil {
		t.Fatal("the source's own workflow must still load")
	}
	s := skipFor(skips, "leak.yaml")
	if s == nil || !strings.Contains(s.Reason, "outside the source") {
		t.Fatalf("the escaping link should be skipped with a reason, got %+v", skips)
	}
}

// A workflow directory that is a link out of the source is not followed.
func TestASymlinkedWorkflowDirectoryLeavingTheSourceIsSkipped(t *testing.T) {
	outside := t.TempDir()
	writeFlow(t, filepath.Join(outside, "elsewhere", "workflow.yaml"), "elsewhere")
	dir := t.TempDir()
	link(t, filepath.Join(outside, "elsewhere"), filepath.Join(dir, "elsewhere"))

	defs, skips := loadWith(t, Source{Name: "proj", Dir: dir})
	if len(defs) != 0 {
		t.Fatalf("loaded through a directory link out of the source: %v", defs)
	}
	if skipFor(skips, "elsewhere") == nil {
		t.Fatalf("no skip was reported: %+v", skips)
	}
}

// A link that stays inside the source is the source's own business.
func TestASymlinkInsideTheSourceStillLoads(t *testing.T) {
	dir := t.TempDir()
	writeFlow(t, filepath.Join(dir, "real", "workflow.yaml"), "real")
	link(t, filepath.Join(dir, "real"), filepath.Join(dir, "alias"))

	defs, skips := loadWith(t, Source{Name: "proj", Dir: dir})
	if defs["proj/real"] == nil {
		t.Fatalf("an inside link broke loading: %+v", skips)
	}
}

// A link to a workflow.yaml beside the workflow, pointing out of the source.
func TestASymlinkedDefinitionFileInAWorkflowDirectoryIsSkipped(t *testing.T) {
	outside := t.TempDir()
	writeFlow(t, filepath.Join(outside, "workflow.yaml"), "stolen")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "wf"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, filepath.Join(outside, "workflow.yaml"), filepath.Join(dir, "wf", "workflow.yaml"))

	defs, skips := loadWith(t, Source{Name: "proj", Dir: dir})
	if len(defs) != 0 || skipFor(skips, "wf") == nil {
		t.Fatalf("defs=%v skips=%+v", defs, skips)
	}
}

// A repository cannot carry its workflows directory as a link to elsewhere.
func TestAWorkflowsDirectoryLinkedOutOfItsRepositoryIsNotLoaded(t *testing.T) {
	outside := t.TempDir()
	writeFlow(t, filepath.Join(outside, "other.yaml"), "other")
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".wfx"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, outside, filepath.Join(repo, ".wfx", "workflows"))

	defs, skips := loadWith(t, RepoSource("proj", repo, ""))
	if len(defs) != 0 {
		t.Fatalf("a repository's workflows directory led out of it: %v", defs)
	}
	if len(skips) != 1 || !strings.Contains(skips[0].Reason, "outside its repository") {
		t.Fatalf("skips = %+v", skips)
	}
}

// A task file that is a link out of the repository is not read either.
func TestASymlinkedTaskFileLeavingTheRepositoryIsRefused(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "t.yaml"),
		[]byte("name: t\nsteps:\n  - id: s\n    run: echo hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	writeFlow(t, filepath.Join(repo, ".wfx", "workflows", "own.yaml"), "own")
	if err := os.MkdirAll(filepath.Join(repo, ".wfx", "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, filepath.Join(outside, "t.yaml"), filepath.Join(repo, ".wfx", "tasks", "t.yaml"))

	defs, skips := loadWith(t, RepoSource("proj", repo, ""))
	if len(defs) != 0 || len(skips) != 1 || !strings.Contains(skips[0].Reason, "outside the source") {
		t.Fatalf("defs=%v skips=%+v", defs, skips)
	}
}

// A tenant's source takes no link at all, even one that stays inside it.
func TestATenantSourceRefusesEveryWorkflowSymlink(t *testing.T) {
	dir := t.TempDir()
	writeFlow(t, filepath.Join(dir, "real.yaml"), "real")
	link(t, filepath.Join(dir, "real.yaml"), filepath.Join(dir, "alias.yaml"))
	writeFlow(t, filepath.Join(dir, "d", "workflow.yaml"), "dirwf")
	link(t, filepath.Join(dir, "d"), filepath.Join(dir, "dlink"))

	defs, skips := loadWith(t, Source{Name: "acme--p", Dir: dir, Links: LinksNone})
	if defs["acme--p/real"] == nil || defs["acme--p/dirwf"] == nil {
		t.Fatalf("the real files must load: %v", defs)
	}
	if len(defs) != 4 { // two workflows, each under its short and qualified name
		t.Fatalf("a link was followed: %v", defs)
	}
	for _, name := range []string{"alias.yaml", "dlink"} {
		if s := skipFor(skips, name); s == nil || !strings.Contains(s.Reason, "tenant") {
			t.Errorf("%s: no tenant skip in %+v", name, skips)
		}
	}
}

// The operator's own directory keeps following links, wherever they lead: it
// is how one workflow is picked up out of a checkout (documented in
// docs/manual/admin-manual.md).
func TestTheOperatorsLocalSourceFollowsLinks(t *testing.T) {
	outside := t.TempDir()
	writeFlow(t, filepath.Join(outside, "co", "workflow.yaml"), "fromcheckout")
	writeFlow(t, filepath.Join(outside, "one.yaml"), "onefile")
	dir := t.TempDir()
	link(t, filepath.Join(outside, "co"), filepath.Join(dir, "co"))
	link(t, filepath.Join(outside, "one.yaml"), filepath.Join(dir, "one.yaml"))

	defs, skips, err := LoadLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if defs["fromcheckout"] == nil || defs["onefile"] == nil || len(skips) != 0 {
		t.Fatalf("defs=%v skips=%+v", defs, skips)
	}
}
