package workflow

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// LinkPolicy is what the loader does with a symlink it finds while reading a
// source. A source is somebody's data — a clone, a checkout, a tenant's
// project — and a link in it must not make the server read a file the source
// does not own: `leak.yaml -> /etc/shadow` is a workflow whose parse error
// quotes the target, and `.wfx/workflows -> <another tenant's>` is that
// tenant's workflows loaded as this one's.
type LinkPolicy int

const (
	// LinksInside, the zero value and so what every source gets unless it is
	// named otherwise: a link is followed only when it resolves inside the
	// source's own directory. One that leaves it is skipped with a warning.
	LinksInside LinkPolicy = iota
	// LinksFollow follows every link. It is the OPERATOR's own workflows
	// directory only: linking a checkout's workflow directory into it is how
	// a server picks up one workflow out of a repository.
	LinksFollow
	// LinksNone refuses every link. A source bound to a tenant is that
	// tenant's data, and nothing it holds may point anywhere.
	LinksNone
)

// linkRule is a LinkPolicy applied to one directory: root is its resolved path.
type linkRule struct {
	policy LinkPolicy
	root   string
}

// followLinks is the rule for a caller with no source around it (`wfx lint`,
// the temporary directory a save validates in): its own files, as before.
var followLinks = linkRule{policy: LinksFollow}

// rule resolves dir for this policy. repo, when set, is the working copy dir
// belongs to: dir itself may then not lead out of it, or a repository could
// carry its `.wfx/workflows` as a link to anywhere.
func (p LinkPolicy) rule(dir, repo string) (linkRule, error) {
	if p == LinksFollow {
		return followLinks, nil
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return linkRule{}, err
	}
	if repo != "" {
		realRepo, err := filepath.EvalSymlinks(repo)
		if err != nil {
			return linkRule{}, err
		}
		if !within(realRepo, real) {
			return linkRule{}, fmt.Errorf("%s resolves to %s, outside its repository %s: not loaded", dir, real, realRepo)
		}
	}
	return linkRule{policy: p, root: real}, nil
}

// check refuses path when it is a symlink the policy does not allow.
func (r linkRule) check(path string) error {
	if r.policy == LinksFollow {
		return nil
	}
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	if r.policy == LinksNone {
		return fmt.Errorf("%s is a symlink; a tenant's workflows must be real files and directories, so it is skipped", path)
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("%s is a symlink that does not resolve (%v), so it is skipped", path, err)
	}
	if !within(r.root, real) {
		return fmt.Errorf("%s is a symlink to %s, outside the source %s, so it is skipped", path, real, r.root)
	}
	return nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
