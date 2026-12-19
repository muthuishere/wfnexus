package gitx

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrUntrustedRepo is what CheckRepo returns. It names the key, which is the
// operator's to read in a log, never a tenant's.
var ErrUntrustedRepo = errors.New("the repository's own config names a program git would run")

// CheckRepo refuses a repository whose own config defines something git runs
// or follows, BEFORE any server git touches a directory a tenant can write:
//
//	filter.*                    clean/smudge/process drivers (run on add, checkout)
//	diff.*                      external diff and textconv drivers
//	merge.*.driver              merge drivers
//	remote.*.uploadpack|receivepack|vcs   programs a remote runs or a helper
//	core.sshCommand, core.gitProxy        programs for a transport
//	gpg.program, gpg.ssh.program, commit.gpgsign, core.worktree
//	include.*, includeIf.*      pulls in a file this check did not read
//
// gitx's own -c flags neutralise most of these anyway; a filter or a merge
// driver cannot be neutralised (see the package comment), so for those this
// refusal is the control. It reads the config files itself and runs no git. A
// directory that is not in a repository is not refused here.
func CheckRepo(dir string) error {
	files, err := configFiles(dir)
	if err != nil {
		return err
	}
	for _, f := range files {
		if err := scanConfig(f); err != nil {
			return err
		}
	}
	return nil
}

// configFiles finds the config files of the repository dir is in: .git/config,
// a linked worktree's gitdir config and its common dir's, config.worktree, or
// a bare repository's config.
func configFiles(dir string) ([]string, error) {
	d, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	for {
		g := filepath.Join(d, ".git")
		if fi, err := os.Lstat(g); err == nil {
			if fi.IsDir() {
				return gitDirConfigs(g), nil
			}
			raw, err := os.ReadFile(g)
			if err != nil {
				return nil, err
			}
			line := strings.TrimSpace(string(raw))
			if !strings.HasPrefix(line, "gitdir:") {
				return nil, fmt.Errorf("%w: %s is not a gitdir file", ErrUntrustedRepo, g)
			}
			gd := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if !filepath.IsAbs(gd) {
				gd = filepath.Join(d, gd)
			}
			return gitDirConfigs(gd), nil
		}
		if _, err := os.Stat(filepath.Join(d, "HEAD")); err == nil {
			if _, err := os.Stat(filepath.Join(d, "config")); err == nil {
				return gitDirConfigs(d), nil // a bare repository
			}
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, nil
		}
		d = parent
	}
}

func gitDirConfigs(gd string) []string {
	out := []string{filepath.Join(gd, "config"), filepath.Join(gd, "config.worktree")}
	if raw, err := os.ReadFile(filepath.Join(gd, "commondir")); err == nil {
		cd := strings.TrimSpace(string(raw))
		if !filepath.IsAbs(cd) {
			cd = filepath.Join(gd, cd)
		}
		out = append(out, filepath.Join(cd, "config"), filepath.Join(cd, "config.worktree"))
	}
	return out
}

func scanConfig(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return nil // no such config file
	}
	defer f.Close()
	section, sub := "", ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 8<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			end := strings.IndexByte(line, ']')
			if end < 0 {
				return fmt.Errorf("%w: unreadable section in %s", ErrUntrustedRepo, path)
			}
			head := line[1:end]
			section, sub = head, ""
			if i := strings.IndexAny(head, " \t"); i >= 0 {
				section = head[:i]
				sub = strings.Trim(strings.TrimSpace(head[i:]), "\"")
			}
			section = strings.ToLower(section)
			// a key may follow the header on the same line
			line = strings.TrimSpace(line[end+1:])
			if line == "" {
				if bad := untrustedSection(section); bad {
					return fmt.Errorf("%w: [%s] in %s", ErrUntrustedRepo, section, path)
				}
				continue
			}
		}
		key := line
		if i := strings.IndexAny(line, "= \t"); i >= 0 {
			key = line[:i]
		}
		value := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line[len(key):]), "="))
		if !strings.HasPrefix(strings.TrimSpace(line[len(key):]), "=") {
			value = "true" // a bare boolean key is enabled
		}
		if i := strings.IndexAny(value, "#;"); i >= 0 {
			value = strings.TrimSpace(value[:i])
		}
		if name, bad := untrustedKey(section, sub, strings.ToLower(key), value); bad {
			return fmt.Errorf("%w: %s in %s", ErrUntrustedRepo, name, path)
		}
	}
	return sc.Err()
}

func untrustedSection(section string) bool {
	switch section {
	case "filter", "diff", "include", "includeif":
		return true
	}
	return false
}

func untrustedKey(section, sub, key, value string) (string, bool) {
	name := section + "." + key
	if sub != "" {
		name = section + "." + sub + "." + key
	}
	switch section {
	case "filter", "diff", "include", "includeif":
		return name, true
	case "merge":
		return name, key == "driver"
	case "remote":
		return name, key == "uploadpack" || key == "receivepack" || key == "vcs"
	case "gpg", "gpg.ssh":
		return name, key == "program"
	case "commit":
		// Git accepts explicit false values; a bare key means true. Unknown
		// spellings are refused rather than enabling repository signing.
		value = strings.ToLower(strings.Trim(value, "\""))
		return name, key == "gpgsign" && value != "" && value != "false" && value != "no" && value != "off" && value != "0"
	case "core":
		return name, key == "sshcommand" || key == "gitproxy" || key == "worktree"
	}
	return name, false
}
