// Package stepexec is the contract between the server and wfx-stepexec, the
// setuid-root helper that runs an ORGANIZATION's step processes as a separate
// low-privilege uid (wfnexus-hosted #41).
//
// The threat: the server runs as uid 10001. A step process running as the
// same uid can read /proc/<server pid>/environ — the server's ORIGINAL
// environment, every secret in it — and anything the server can read: the
// secrets key, the database files, every other run's workspace. An env
// allowlist does not help against that; only a different uid does.
//
// Everything that decides WHETHER a step may run, and as WHAT, is in this
// package as pure functions over values, so it is unit-tested on any OS. The
// syscalls that act on those decisions live in cmd/wfx-stepexec (Linux only).
//
// The target uid is one per run, chosen by the server from the compiled range
// UIDMin..UIDMax and passed as --uid. The helper refuses any value outside that
// range (ValidUID); no flag or environment variable can widen the range.
package stepexec

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

const (
	// UIDMin..UIDMax is the compiled range an organization run's uid comes
	// from: one uid per run (gid the same number), so one run can neither
	// read nor signal another. The helper takes the uid as an argument and
	// refuses anything outside this range — root, the server (10001) and
	// every system user included. No passwd entry is needed: ids are numbers.
	UIDMin = 20000
	UIDMax = 29999
	// CallerUID is the server (user wfx). The helper refuses any other real
	// uid; its file mode (root:wfx 4750) already keeps everyone else out.
	CallerUID = 10001
	CallerGID = 10001
	// StepRoot holds every organization run's directory. It is NOT under
	// /data (0700, the server's: the secrets key, sqlite, every
	// default-tenant run), so a step can reach its own run and nothing of the
	// server's. root:root 0711: anyone may enter, nobody but root (the
	// helper's --init and --rmdir) may create, rename or remove an entry —
	// so no run can swap its directory, or another's, for a link.
	StepRoot = "/var/lib/wfx-steps"
	// TmpName is the run's own temp dir inside its run directory (0700, the
	// run's uid): TMPDIR, TMP and TEMP point there.
	TmpName = ".tmp"
	// HelperPath is where the image installs the helper (root:wfx 4750).
	HelperPath = "/usr/local/libexec/wfx-stepexec"
	// BrowserGID is the group that owns the image's Chromium directory
	// (root:wfxbrowser 0750). A run uid is in no group, so no step can start
	// Chromium; the helper adds this group for a web.* step only (--browser),
	// the one kind of step that takes a browser slot (engine/webslots.go).
	BrowserGID = 10002
	// EgressMarker is written by the container entrypoint once the firewall
	// rules for the run uids are installed; with it present the helper
	// re-checks those rules at every spawn.
	EgressMarker = "/run/wfx-egress-deny"
	// MaxEnvBytes caps the env file.
	MaxEnvBytes = 1 << 20
	// MaxEnvEntries caps how many variables a step may be given.
	MaxEnvEntries = 4096
)

// The per-run resource ceilings the helper applies to a step process (as the
// run's uid, before the exec): an address-space cap, a file-size cap and a
// process cap. RLIMIT_NPROC counts per REAL uid, and a run's uid is one per
// run (engine.allocRunUID hands a uid to exactly one live run), so the
// process cap is per run, not per step. RLIMIT_CORE is always 0 (a run's
// core dump is its memory, written to its directory — nothing should read
// one). The server passes its configured values as flags (WFX_STEP_RLIMIT_*);
// a caller that passes nothing still gets these compiled defaults.
const (
	DefaultRLimitNProc = 256
	// DefaultRLimitASBytes leaves generous headroom over what the image's
	// agent CLIs measure at (docs/step-user.md has the numbers; opencode's
	// runtime reserves multiple GiB of virtual space, so this is GiB, not MiB).
	DefaultRLimitASBytes = 12 << 30
	// DefaultRLimitFSizeBytes caps one file a step writes; the run's whole
	// directory is the engine's disk watchdog's job (WFX_STEP_DISK_LIMIT).
	DefaultRLimitFSizeBytes = 2 << 30
	// The browser profile: a web.* step's own ceilings (engine.webRLimits),
	// for headless Chromium. RLIMIT_NPROC counts threads, and Chromium runs
	// dozens; it starts at 128 and fails at 64. RLIMIT_AS counts reserved
	// virtual space, which V8 and the allocator map up front: in the image
	// Chromium hangs at 72 GiB and starts at 80 GiB, and it reserves in
	// proportion to the cap it is given. The default sits well above the
	// threshold (docs/step-user.md has the measurements).
	DefaultRLimitWebNProc   = 1024
	DefaultRLimitWebASBytes = 256 << 30
	// The resident-memory ceilings the engine's RSS watchdog enforces on the
	// sum of VmRSS over every process of a run's uid (WFX_STEP_RSS_LIMIT and
	// WFX_STEP_RSS_LIMIT_WEB; the measurements are in docs/step-user.md).
	DefaultRSSLimitBytes    = 2 << 30
	DefaultRSSLimitWebBytes = 3 << 30
	// The bounds a flag value is held to: a misconfigured server may weaken
	// the caps within these, never remove them.
	MinRLimitNProc = 16
	MaxRLimitNProc = 65536
	MinRLimitBytes = 64 << 20
	MaxRLimitBytes = 1 << 40
)

// RLimits are the caps the engine passes to the helper. A zero field means
// "the compiled default", which the helper applies.
type RLimits struct {
	NProc int   // RLIMIT_NPROC, processes of the run's uid
	AS    int64 // RLIMIT_AS, bytes of address space per process
	FSize int64 // RLIMIT_FSIZE, bytes of one written file
}

// Exit codes: one per refusal, all in a range a step's own exit codes are
// unlikely to use, so the server can say WHY a step never started. A child
// that did start exits with its own code (128+signal when killed).
const (
	ExitUsage            = 210 // unknown flag, missing --, a value where none belongs
	ExitNotSetuid        = 211 // not running with euid 0: not installed setuid, or no_new_privs set
	ExitCaller           = 212 // the real uid is not the server's
	ExitEnvFile          = 213 // env file: not a regular file, not the caller's, group/other bits, links
	ExitEnvEntry         = 214 // env file: a malformed entry, or too large
	ExitWorkdir          = 215 // work dir: relative, not a directory, or outside StepRoot
	ExitWorkdirOwner     = 216 // work dir: the run directory is not owned by the run uid
	ExitTargetRelative   = 217 // target: not an absolute path
	ExitTargetNotAllowed = 218 // target: not in the compiled-in allowlist
	ExitTargetSymlink    = 219 // target: a symlink that resolves outside the allowlist
	ExitDropGroups       = 220 // setgroups([]) failed
	ExitDropGID          = 221 // setgid failed
	ExitDropUID          = 222 // setuid failed
	ExitVerify           = 223 // after the drop: an id is not the run uid/gid, groups not empty, or root came back
	ExitNoNewPrivs       = 224 // PR_SET_NO_NEW_PRIVS failed or did not stick
	ExitCloseFDs         = 225 // could not mark fds above 2 close-on-exec
	ExitChdir            = 226 // chdir into the work dir failed (as the run uid)
	ExitExec             = 227 // execve failed
	ExitSpawn            = 228 // the supervisor could not start the dropped child
	ExitInit             = 229 // --init: bad name, or the run directory could not be made
	ExitParentGone       = 230 // the server died before the step started
	ExitUID              = 231 // --uid missing, malformed, or outside UIDMin..UIDMax
	ExitEgress           = 232 // the egress firewall rules for the run uids are not in place (checked at every spawn)
	ExitSnapshot         = 233 // --ro-snapshot: the read-only copy could not be made
	ExitFirewall         = 234 // --oc-fw: the per-port firewall rule could not be added, removed or found
	ExitRLimit           = 235 // a resource limit could not be applied before the exec
	ExitDiskOver         = 236 // --du: the run directory is over the limit it was measured against
	ExitRSSOver          = 237 // --rss: the run's processes hold more resident memory than the limit
	ExitRSSMeasure       = 238 // --rss: the run's memory could not be measured (never read as "under the limit")
)

// OCPortMin..OCPortMax is the range a turn's agent server port is drawn from
// (an agent CLI's private loopback server, one per turn). Below the kernel's
// ephemeral range, above the privileged ports, clear of the proxy and the API.
const (
	OCPortMin = 10000
	OCPortMax = 29999
)

// ROSuffix names a run's READ-ONLY copy: StepRoot/<run>.ro, root's, made by the
// helper (--ro-snapshot) for steps that must not change the checkout. It is a
// sibling of the run directory, not inside it: the run uid owns its own
// directory and could rename an entry in it, but not one in the step root.
const ROSuffix = ".ro"

// Reason names an exit code, for the server's error message. It never
// contains a value from the step's env.
func Reason(code int) string {
	switch code {
	case ExitUsage:
		return "bad arguments"
	case ExitNotSetuid:
		return "the helper is not running as setuid root (not installed 4750 root:wfx, or no_new_privs/allowPrivilegeEscalation=false blocks it)"
	case ExitCaller:
		return "the helper was not started by the server's uid"
	case ExitEnvFile:
		return "the env file is not a private regular file of the server's"
	case ExitEnvEntry:
		return "the env file has a malformed or oversized entry"
	case ExitWorkdir:
		return "the work dir is not a directory under " + StepRoot
	case ExitWorkdirOwner:
		return "the run directory is not owned by the step user"
	case ExitTargetRelative:
		return "the program is not an absolute path"
	case ExitTargetNotAllowed:
		return "the program is not one a step may run"
	case ExitTargetSymlink:
		return "the program is a symlink to one a step may not run"
	case ExitDropGroups, ExitDropGID, ExitDropUID, ExitVerify:
		return "dropping to the step user failed"
	case ExitNoNewPrivs:
		return "could not set no_new_privs"
	case ExitCloseFDs:
		return "could not close inherited descriptors"
	case ExitChdir:
		return "the step user cannot enter the work dir"
	case ExitExec:
		return "the program could not be started"
	case ExitSpawn:
		return "the helper could not start the step"
	case ExitInit:
		return "the run directory could not be created"
	case ExitParentGone:
		return "the server went away before the step started"
	case ExitUID:
		return "the run's uid is not one a step may run as"
	case ExitEgress:
		return "the egress firewall rules for the run uids are not in place"
	case ExitSnapshot:
		return "the read-only copy of the workspace could not be made"
	case ExitFirewall:
		return "the per-port firewall rule for the agent server could not be set"
	case ExitRLimit:
		return "a resource limit could not be applied"
	case ExitDiskOver:
		return "the run directory is over its disk limit"
	case ExitRSSOver:
		return "the run's processes are over their memory limit"
	case ExitRSSMeasure:
		return "the run's memory could not be measured"
	}
	return ""
}

// IsRefusal says whether an exit code is one of the helper's own.
func IsRefusal(code int) bool { return Reason(code) != "" }

// Refusal is a helper refusal, as an error.
type Refusal struct {
	Code int
	Msg  string
}

func (r *Refusal) Error() string { return fmt.Sprintf("wfx-stepexec: %s (exit %d)", r.Msg, r.Code) }

func refuse(code int, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Request is a parsed command line. Every form names the run's uid.
//
//	wfx-stepexec --uid <n> --init <name>     make StepRoot/<name>, 0700, owned by n
//	wfx-stepexec --uid <n> --rmdir <name>    remove StepRoot/<name> once empty, if n's
//	wfx-stepexec --uid <n> --ro-snapshot <name>  copy StepRoot/<name>/repo to the root-owned StepRoot/<name>.ro/repo
//	wfx-stepexec --uid <n> --kill            kill every process of uid n
//	wfx-stepexec --uid <n> --du <name> [--limit <bytes>]  measure StepRoot/<name> (st_blocks, no symlink followed)
//	wfx-stepexec --uid <n> [--browser] [--rlimit-nproc N] [--rlimit-as BYTES] [--rlimit-fsize BYTES] [--env-file <path>] --workdir <dir> -- <absolute program> [args...]
//
// --workdir . is the directory the helper was started in, held to the same
// rule (CheckWorkdir) once resolved.
type Request struct {
	// UID is the run's uid (and gid), in UIDMin..UIDMax.
	UID int
	// Init, when set, creates StepRoot/<Init> for UID and exits.
	Init string
	// Rmdir, when set, removes the (empty) StepRoot/<Rmdir> of UID.
	Rmdir string
	// Snapshot, when set, makes StepRoot/<Snapshot>.ro/repo: a root-owned,
	// read-only copy of the run's checkout (owner root, group the run's gid;
	// dirs 0750, files 0640, or 0750 with an exec bit).
	Snapshot string
	// OCFw, when set, is one of add | del | has | flush: the firewall rule that
	// lets ONLY UID reach the loopback port Port (the turn's agent server), and
	// rejects every other run uid. flush takes no port and removes every such rule
	// of UID.
	OCFw string
	Port int
	// Kill kills every process of UID and exits.
	Kill bool
	// DU, when set, measures StepRoot/<DU> from the run directory down:
	// allocated blocks (st_blocks), no symlink followed, a hardlinked inode
	// counted once. The total is printed; over Limit the walk stops early and
	// the exit code is ExitDiskOver. Limit 0 walks the whole tree.
	DU string
	// RSS, when set, sums the resident memory (VmRSS) of every process whose
	// real uid is UID, prints the total in bytes and exits. Over Limit the
	// exit code is ExitRSSOver; Limit 0 only measures.
	RSS   bool
	Limit int64
	// Browser, in the exec form, keeps BrowserGID as the step's one
	// supplementary group, so the step can run the image's Chromium.
	Browser bool
	// RLimits are the caps the exec form applies before the exec; a zero
	// field is the compiled default.
	RLimits
	EnvFile string
	Workdir string
	// Argv is the program and its arguments, Argv[0] the program as given.
	Argv []string
}

// Parse reads the helper's arguments (without argv[0]). Every flag is listed
// here; anything else — including any attempt to name a uid — is a usage
// error.
func Parse(args []string) (Request, error) {
	var r Request
	for i := 0; i < len(args); i++ {
		a := args[i]
		val := func() (string, error) {
			if i+1 >= len(args) || args[i+1] == "" {
				return "", refuse(ExitUsage, "%s needs a value", a)
			}
			i++
			return args[i], nil
		}
		var err error
		switch a {
		case "--uid":
			if r.UID != 0 {
				return r, refuse(ExitUsage, "--uid given twice")
			}
			var v string
			if v, err = val(); err == nil {
				if r.UID, err = ParseUID(v); err != nil {
					return r, err
				}
			}
		case "--rmdir":
			if r.Rmdir != "" {
				return r, refuse(ExitUsage, "--rmdir given twice")
			}
			r.Rmdir, err = val()
		case "--ro-snapshot":
			if r.Snapshot != "" {
				return r, refuse(ExitUsage, "--ro-snapshot given twice")
			}
			r.Snapshot, err = val()
		case "--oc-fw":
			if r.OCFw != "" {
				return r, refuse(ExitUsage, "--oc-fw given twice")
			}
			r.OCFw, err = val()
		case "--port":
			if r.Port != 0 {
				return r, refuse(ExitUsage, "--port given twice")
			}
			var v string
			if v, err = val(); err == nil {
				r.Port, err = ParsePort(v)
			}
		case "--kill":
			r.Kill = true
		case "--du":
			if r.DU != "" {
				return r, refuse(ExitUsage, "--du given twice")
			}
			r.DU, err = val()
		case "--rss":
			r.RSS = true
		case "--browser":
			r.Browser = true
		case "--limit":
			if r.Limit != 0 {
				return r, refuse(ExitUsage, "--limit given twice")
			}
			var v string
			if v, err = val(); err == nil {
				r.Limit, err = ParseBound(v, 1, MaxRLimitBytes)
			}
		case "--rlimit-nproc":
			if r.NProc != 0 {
				return r, refuse(ExitUsage, "--rlimit-nproc given twice")
			}
			var v string
			if v, err = val(); err == nil {
				var n int64
				if n, err = ParseBound(v, MinRLimitNProc, MaxRLimitNProc); err == nil {
					r.NProc = int(n)
				}
			}
		case "--rlimit-as":
			if r.AS != 0 {
				return r, refuse(ExitUsage, "--rlimit-as given twice")
			}
			var v string
			if v, err = val(); err == nil {
				r.AS, err = ParseBound(v, MinRLimitBytes, MaxRLimitBytes)
			}
		case "--rlimit-fsize":
			if r.FSize != 0 {
				return r, refuse(ExitUsage, "--rlimit-fsize given twice")
			}
			var v string
			if v, err = val(); err == nil {
				r.FSize, err = ParseBound(v, MinRLimitBytes, MaxRLimitBytes)
			}
		case "--init":
			if r.Init != "" {
				return r, refuse(ExitUsage, "--init given twice")
			}
			r.Init, err = val()
		case "--env-file":
			if r.EnvFile != "" {
				return r, refuse(ExitUsage, "--env-file given twice")
			}
			r.EnvFile, err = val()
		case "--workdir":
			if r.Workdir != "" {
				return r, refuse(ExitUsage, "--workdir given twice")
			}
			r.Workdir, err = val()
		case "--":
			r.Argv = append([]string{}, args[i+1:]...)
			i = len(args)
		default:
			return r, refuse(ExitUsage, "unknown argument %q", a)
		}
		if err != nil {
			return r, err
		}
	}
	if r.UID == 0 {
		return r, refuse(ExitUID, "--uid is required")
	}
	modes := 0
	for _, on := range []bool{r.Init != "", r.Rmdir != "", r.Kill, r.Snapshot != "", r.OCFw != "", r.DU != "", r.RSS} {
		if on {
			modes++
		}
	}
	if modes > 1 {
		return r, refuse(ExitUsage, "--init, --rmdir, --ro-snapshot, --du, --rss and --kill are separate")
	}
	if r.Limit != 0 && r.DU == "" && !r.RSS {
		return r, refuse(ExitUsage, "--limit belongs to --du and --rss")
	}
	if r.Port != 0 && r.OCFw == "" {
		return r, refuse(ExitUsage, "--port belongs to --oc-fw")
	}
	if r.OCFw != "" {
		switch r.OCFw {
		case "add", "del", "has":
			if r.Port == 0 {
				return r, refuse(ExitUsage, "--oc-fw %s needs --port", r.OCFw)
			}
		case "flush":
			if r.Port != 0 {
				return r, refuse(ExitUsage, "--oc-fw flush takes no --port")
			}
		default:
			return r, refuse(ExitUsage, "--oc-fw is add, del, has or flush")
		}
	}
	if modes == 1 {
		if r.EnvFile != "" || r.Workdir != "" || r.Argv != nil || r.NProc != 0 || r.AS != 0 || r.FSize != 0 || r.Browser {
			return r, refuse(ExitUsage, "--init, --rmdir, --du, --rss and --kill take nothing else")
		}
		if name := r.Init + r.Rmdir + r.Snapshot + r.DU; !r.Kill && !r.RSS && r.OCFw == "" && !ValidRunName(name) {
			return r, refuse(ExitInit, "not a run directory name")
		}
		return r, nil
	}
	if r.Workdir == "" {
		return r, refuse(ExitUsage, "--workdir is required")
	}
	if len(r.Argv) == 0 || r.Argv[0] == "" {
		return r, refuse(ExitUsage, "no program after --")
	}
	return r, nil
}

// StepGroups is the supplementary groups a step process runs with: none, or
// only BrowserGID for a web step.
func StepGroups(browser bool) []int {
	if browser {
		return []int{BrowserGID}
	}
	return []int{}
}

// ParsePort reads a turn's agent-server port: plain decimal digits inside
// OCPortMin..OCPortMax.
func ParsePort(v string) (int, error) {
	if v == "" || len(v) > 5 || v[0] == '0' {
		return 0, refuse(ExitUsage, "port %q is not an agent server port", v)
	}
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0, refuse(ExitUsage, "port %q is not an agent server port", v)
		}
		n = n*10 + int(c-'0')
	}
	if n < OCPortMin || n > OCPortMax {
		return 0, refuse(ExitUsage, "port %d is outside %d..%d", n, OCPortMin, OCPortMax)
	}
	return n, nil
}

// ParseBound reads a resource-limit value: plain decimal digits, no sign, no
// leading zero, inside [min, max]. A misconfigured limit is a usage error;
// the bounds are the helper's, so no flag can uncap a run.
func ParseBound(v string, min, max int64) (int64, error) {
	if v == "" || len(v) > 12 || v[0] == '0' {
		return 0, refuse(ExitUsage, "limit %q is not plain decimal", v)
	}
	n := int64(0)
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0, refuse(ExitUsage, "limit %q is not plain decimal", v)
		}
		n = n*10 + int64(c-'0')
	}
	if n < min || n > max {
		return 0, refuse(ExitUsage, "limit %d is outside %d..%d", n, min, max)
	}
	return n, nil
}

// ParseUID reads a run uid: plain decimal digits, no sign, no leading zero,
// inside UIDMin..UIDMax. Root, the server and every system or login user
// are outside the range and refused.
func ParseUID(v string) (int, error) {
	if v == "" || len(v) > 5 || v[0] == '0' {
		return 0, refuse(ExitUID, "uid %q is not a run uid", v)
	}
	n := 0
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0, refuse(ExitUID, "uid %q is not a run uid", v)
		}
		n = n*10 + int(c-'0')
	}
	if !ValidUID(n) {
		return 0, refuse(ExitUID, "uid %d is outside %d..%d", n, UIDMin, UIDMax)
	}
	return n, nil
}

// ValidUID says whether n is a run uid.
func ValidUID(n int) bool { return n >= UIDMin && n <= UIDMax }

// ValidRunName is a run directory's name: one path element, no dots at the
// front, nothing a shell or a path would read specially.
func ValidRunName(name string) bool {
	if name == "" || len(name) > 128 || name[0] == '.' || name[0] == '-' || strings.HasSuffix(name, ROSuffix) {
		return false
	}
	for _, c := range name {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
	}
	return true
}

// ParseEnv decodes an env file: NUL-separated NAME=VALUE entries. The child's
// environment is exactly these and nothing else; the helper never passes its
// own on. A later duplicate wins, as in os/exec.
func ParseEnv(b []byte) ([]string, error) {
	if len(b) > MaxEnvBytes {
		return nil, refuse(ExitEnvEntry, "env file over %d bytes", MaxEnvBytes)
	}
	var out []string
	idx := map[string]int{}
	for _, raw := range bytes.Split(b, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		kv := string(raw)
		name, _, ok := strings.Cut(kv, "=")
		if !ok || !validEnvName(name) {
			// The entry itself is never echoed: it may be a secret.
			return nil, refuse(ExitEnvEntry, "an entry is not NAME=VALUE with a valid name")
		}
		if j, seen := idx[name]; seen {
			out[j] = kv
			continue
		}
		if len(out) >= MaxEnvEntries {
			return nil, refuse(ExitEnvEntry, "more than %d entries", MaxEnvEntries)
		}
		idx[name] = len(out)
		out = append(out, kv)
	}
	return out, nil
}

func validEnvName(n string) bool {
	if n == "" {
		return false
	}
	for i, c := range n {
		ok := c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || i > 0 && c >= '0' && c <= '9'
		if !ok {
			return false
		}
	}
	return true
}

// EncodeEnv is ParseEnv's inverse, for the server. An entry with a NUL (which
// no environment can hold) is an error, never truncated silently.
func EncodeEnv(env []string) ([]byte, error) {
	var b bytes.Buffer
	for _, kv := range env {
		if strings.IndexByte(kv, 0) >= 0 {
			return nil, errors.New("an env value contains a NUL byte")
		}
		name, _, ok := strings.Cut(kv, "=")
		if !ok || !validEnvName(name) {
			continue // not something an environment can carry
		}
		b.WriteString(kv)
		b.WriteByte(0)
	}
	return b.Bytes(), nil
}

// FileInfo is what the helper learns about a path with lstat/fstat.
type FileInfo struct {
	UID     int
	Mode    uint32 // permission and special bits (fs.FileMode.Perm|setuid...) as st_mode&07777
	Regular bool
	Dir     bool
	Symlink bool
	Nlink   uint64
}

// CheckEnvFile is the rule for the env file, applied to an lstat before it is
// opened and an fstat after: a regular file, not a link of any kind, owned
// by the CALLER's real uid, with no group or other bits. It is opened as
// root, so this is what keeps the helper from reading anything the server
// could not already read itself.
func CheckEnvFile(fi FileInfo, callerUID int) error {
	switch {
	case fi.Symlink:
		return refuse(ExitEnvFile, "env file is a symlink")
	case !fi.Regular:
		return refuse(ExitEnvFile, "env file is not a regular file")
	case fi.UID != callerUID:
		return refuse(ExitEnvFile, "env file is not owned by the caller")
	case fi.Mode&0o077 != 0:
		return refuse(ExitEnvFile, "env file is readable or writable by others")
	case fi.Nlink != 1:
		return refuse(ExitEnvFile, "env file has more than one link")
	}
	return nil
}

// Resolver resolves symlinks in an absolute path (filepath.EvalSymlinks).
type Resolver func(string) (string, error)

// Stat lstats one path (no symlink following).
type Stat func(string) (FileInfo, error)

// CheckTarget decides whether the program may run: it is absolute, and its
// fully resolved path is on the allowlist. The returned path is the resolved
// one, and that is what is executed — a symlink swapped after the check
// changes nothing.
func CheckTarget(target string, resolve Resolver) (string, error) {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return "", refuse(ExitTargetRelative, "program %q is not a clean absolute path", target)
	}
	real, err := resolve(target)
	if err != nil {
		return "", refuse(ExitTargetNotAllowed, "program %q does not resolve", target)
	}
	if AllowedProgram(real) {
		return real, nil
	}
	if real != target {
		return "", refuse(ExitTargetSymlink, "program %q resolves to %q, which a step may not run", target, real)
	}
	return "", refuse(ExitTargetNotAllowed, "program %q is not one a step may run", target)
}

// CheckWorkdir decides the directory the step starts in: an absolute path
// that resolves (symlinks included) to StepRoot/<run>[/...], where the run
// directory itself is a real directory owned by the run's uid — made by
// --init for that uid, never by the server. Returns the resolved path.
func CheckWorkdir(dir string, root string, uid int, resolve Resolver, lstat Stat) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", refuse(ExitWorkdir, "work dir is not absolute")
	}
	real, err := resolve(filepath.Clean(dir))
	if err != nil {
		return "", refuse(ExitWorkdir, "work dir does not resolve")
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", refuse(ExitWorkdir, "work dir is not under %s", root)
	}
	run := strings.SplitN(rel, string(filepath.Separator), 2)[0]
	// <run>.ro is the run's read-only copy (root's); the run it belongs to is
	// the one that must be the uid's.
	readOnly := strings.HasSuffix(run, ROSuffix)
	run = strings.TrimSuffix(run, ROSuffix)
	runDir := filepath.Join(root, run)
	fi, err := lstat(runDir)
	if err != nil || fi.Symlink || !fi.Dir {
		return "", refuse(ExitWorkdir, "run directory is not a directory")
	}
	if !ValidUID(uid) || fi.UID != uid {
		return "", refuse(ExitWorkdirOwner, "run directory is owned by uid %d, not %d", fi.UID, uid)
	}
	if fi.Mode&0o002 != 0 {
		return "", refuse(ExitWorkdirOwner, "run directory is world-writable")
	}
	if readOnly {
		ro, err := lstat(runDir + ROSuffix)
		if err != nil || ro.Symlink || !ro.Dir || ro.UID != 0 || ro.Mode&0o022 != 0 {
			return "", refuse(ExitWorkdirOwner, "read-only copy is not a root-owned directory")
		}
	}
	if real != runDir {
		leaf, err := lstat(real)
		if err != nil || !leaf.Dir {
			return "", refuse(ExitWorkdir, "work dir is not a directory")
		}
	}
	return real, nil
}

// allowedPrograms is every program a step may be started as, by its RESOLVED
// path in the server image (the hosted root Dockerfile, alpine). bash/sh are what a
// `run:` step and the agent `bash` tool execute; git is what the server runs
// in an organization's workspace on its behalf; the rest are the agent CLIs
// the installer allowlist (internal/engine/installers.go) puts in the image.
// A program a step's shell starts after that is not checked: by then it is
// already the step user, with no_new_privs.
var allowedPrograms = []string{
	"/bin/bash",
	"/bin/busybox", // /bin/sh on alpine
	"/usr/bin/git",
	// opencode (the default provider): opencode's own v2 release binary
	// (the image's Dockerfile; npm's opencode-ai stops at 1.x)
	"/usr/local/lib/opencode/bin/opencode",
	// npm -g installs (codex and copilot by AGENT_TOOLS)
	"/usr/local/lib/node_modules/@openai/codex/bin/codex.js",
	"/usr/local/lib/node_modules/@github/copilot/npm-loader.js",
	// vendor installers (claude, devin), run as wfx at image build; the
	// version directory is the only part that varies
	"/home/wfx/.local/share/claude/versions/*",
	"/home/wfx/.local/share/devin/cli/_versions/*/bin/devin",
}

// AllowedProgram says whether a resolved path is on the allowlist. A pattern
// segment `*` matches one path element only (path.Match), so no pattern can
// reach outside its directory.
func AllowedProgram(real string) bool {
	if !filepath.IsAbs(real) || filepath.Clean(real) != real {
		return false
	}
	for _, p := range allowedPrograms {
		if ok, _ := path.Match(p, real); ok {
			return true
		}
	}
	return false
}

// AllowedPrograms is the allowlist, for the docs and the tests.
func AllowedPrograms() []string { return append([]string{}, allowedPrograms...) }
