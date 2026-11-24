# Run uids: an organization's steps do not run as the server, or as each other

wfnexus-hosted #41 and #42. Code: `apps/api/internal/stepexec` (the rules),
`apps/api/cmd/wfx-stepexec` (the setuid helper), `apps/api/internal/engine/stepuid.go`
(where the engine uses it).

## The threat

`wfx-server` runs as uid 10001 (`wfx`). Before #41 every process a step started
(a `run:` shell, an agent CLI or ACP agent, the agent's `bash` tool) ran as the
same uid. The env allowlist (`byok.go`) decides what such a process is *given*;
it cannot decide what the process can *read*. A process with the server's uid can:

- read `/proc/<server pid>/environ`: the server's environment as it was at exec,
  with every secret in it. Scrubbing `os.Environ()` later changes nothing there.
- read `/data/secret.key`, which opens every sealed value in the env store.
- read the database and every other run's workspace under `/data`.

For a single-owner install that is the owner's own code running on the owner's
machine. For an organization's project it means one customer's workflow can read
the platform's secrets and every other customer's data.

## The design

**A uid per run.** Each organization run gets its own uid, with gid set to the same
number, from the compiled range 20000–29999. The helper refuses anything outside the
range: 0, 10001 (the server), 10002 and every system user. It uses the ids by number,
so no passwd entry exists or is needed (`id` prints bare numbers). The server picks a
uid that no other live run holds and that has no process running, and records it in
`$WFX_WORKDIR/.step-uids.json`. The run directory is owned by that uid, so it is also
the record: a resumed run is given the same uid back. Two runs never share a uid, so
neither can read the other's `/proc/<pid>/environ`, files or temp dir, or signal it.

**A setuid helper, `wfx-stepexec`.** It is installed at
`/usr/local/libexec/wfx-stepexec` as `root:wfx 4750`, so only the server's group can
start it. It is written in Go and runs no shell. Every form names the run's uid:

```
wfx-stepexec --uid N --init <run>      make /var/lib/wfx-steps/<run>, 0711, owned N:N (as root)
wfx-stepexec --uid N --rmdir <run>     remove it once empty, if it is N's (as root)
wfx-stepexec --uid N --kill            kill every process of uid N (as N)
wfx-stepexec --uid N [--env-file F] --workdir D -- /abs/program args...
```

To run a program, it does the following, in order:

1. Refuses unless it really is euid 0 (installed setuid, no `no_new_privs`) and its
   real uid is 10001. `--uid` must be plain decimal inside the range. `+20000`,
   `020000`, `2e4` and 32-bit wraparounds are all refused (exit 231).
2. Reads the step's environment from `--env-file` while still root. The file must be
   a regular file, not a symlink, owned by the caller's real uid, with no group or
   other bits, and one link. It is checked by lstat before the open and by fstat
   after. The helper's own environment is never passed on.
3. Checks the program. The path must be absolute and clean, and the symlink-resolved
   path must be on the compiled-in allowlist: bash, busybox (`/bin/sh`), git, and the
   agent CLIs the image installs. The resolved path is what gets executed.
4. Checks the work dir. It must resolve to `/var/lib/wfx-steps/<run>[/...]`, and the
   run directory must be a real directory owned by uid N.
5. Marks every fd above 2 close-on-exec.
6. Calls `setgroups([])`, then `setgid(N)`, then `setuid(N)`. Every return is checked.
   It then verifies that the real, effective and saved uid and gid are all N, that
   there are no supplementary groups, and that `setuid(0)` fails.
7. Sets `PR_SET_NO_NEW_PRIVS`, then the parent-death signal. It chdirs as N and sets
   umask 077. `TMPDIR`, `TMP` and `TEMP` all point at the run's own temp dir,
   `<run>/.tmp` (0700, made by N, whatever the env file said). Then it execs.

Each refusal has its own exit code (210–231, `stepexec.Exit*`). Messages carry
reasons, never values.

**Two processes, so a step can still be cancelled.** The supervisor starts the
child stage, then drops to real uid 10001, effective uid N and saved uid 10001. The
server can still signal it, it can signal the run, and it holds no root. It relays
SIGTERM and the other signals to the step's process group. 2 s after the first one
it SIGKILLs the group, everything re-parented to it (it is a child subreaper, so
`setsid` and double forks land there), and every process of uid N. It never uses
`kill(-1)`, which from real uid 10001 would reach the server. At the end of an
organization's run, the server runs `--kill` for the run's uid before it removes the
run directory. That catches what outlived a supervisor killed outright, such as an
agent CLI cancelled by its adapter.

**Where the work happens.** `/data` stays `0700 wfx`.
- **Step root:** `/var/lib/wfx-steps` is `root:root 0711`. Anyone may enter it, but
  only the helper (`--init`, `--rmdir`) creates or removes an entry, so no run can
  rename or replace its own directory or another's.
- **Run directory:** `<run>` is `N:N 0711`. Others may pass through it and list
  nothing in it. Inside, the run's umask is 077, so its files are 0600 and its
  directories 0700.
- **Workspace and temp dir:** the workspace root `repo` is 0711, so the server can
  start an ACP agent there. `.tmp` is 0700.

**The rule for the server: it never writes, deletes, reads or runs anything by
path in an organization's run directory.** It cannot even open one, since 0711 lets
it pass through, not read. Everything goes through the helper as the run's uid:
- **Checkout:** a `git bundle` of the project's checkout is streamed to the run, and
  the run clones it. A `repo_url` is cloned by the run, without any of the server's
  credentials. `isolate: false` is refused.
- **Files in:** the workflow's `files:`, a retried run's artifact and a step's data
  files are unpacked by the run (busybox tar). Module call dirs are made by the run.
- **Story files:** they are made by the run in `<run>/.wfx/` and read back with
  `cat` as the run, so the server never opens them.
- **Files out:** the run's archive is packed by the run, an attachment is read by the
  run, and a module call's files are fingerprinted from a tar the run makes.
- **Git:** every git command the server needs (diff, archive, `rev-parse`, restore)
  runs as the run's uid. Otherwise a planted `core.fsmonitor` would run as the
  server. The run is read off the path as given, and through the server's link
  `$WFX_WORKDIR/<run>`, never by resolving inside the run.
- **Removal:** the run's directory is emptied by the run, then `--rmdir`.
- **Refused:** `mount:` and the `devin` preset for organizations. `${VAR}` in an
  organization's step `env:` resolves against its own env only.

**What runs as the run's uid.** Every step process of an organization's project:
- `run:` steps.
- Agent CLIs and ACP agents. The helper becomes the adapter's binary. The adapter's
  own files (the rendered prompt) go to a private scratch dir of the server's.
- The agent's `bash` tool. A call that names a directory gets a `cd` inside the
  command, so the server never enters the run.

**What an organization's agent does not get.** The toolnexus built-ins that act on
files from inside the server (`read`, `write`, `edit`, `apply_patch`, `grep`, `glob`,
and any built-in added later) are withheld: an allowlist of `bash`, `webfetch`,
`question` and `todowrite`. A call the model makes anyway is refused as an unknown
tool. A default-tenant agent keeps them all.

**Local listeners.** Every listener a step can reach on this machine:
- **`wfx-server`** (`WFX_ADDR`, `:8090` in the image) requires authentication on
  every `/api/` route. A loopback-only bind would make the API ask for no credentials
  (`api.isLoopback`), so an organization's steps are refused while the API is bound to
  loopback. Non-API paths serve the public UI shell, and `/api/health` answers
  `{"ok":true}`.
- **The in-process mock model endpoint** (127.0.0.1, ephemeral port, started only for
  the `mock` provider) now requires a per-process bearer token, and answers 401
  without it.
- **Nothing else.** There is no pprof, expvar or metrics listener in the code. MCP
  servers are stdio, and an organization's connections are outbound HTTP. `carry` and
  the built-in installers run before or beside the server, and none of them listens.

The container test scans `/proc/net/tcp{,6}` from an organization's step and asks
every listening port for data: 401, or a refused connection, on every API and
model path.

The decision is `projectIsolated` (`byok.go`), which fails closed. Default-tenant
projects run exactly as before.

**Fail closed.** An organization's run is refused, with the reason, if:
- the helper is missing, is not `root:wfx 4750` setuid, or the platform is not
  Linux;
- `/var/lib/wfx-steps` is not root's and writable by root only;
- `/data`, the secrets key or the database is readable by a run uid;
- the API is bound to loopback.

Nothing ever falls back to running as the server.

## Deploying it

The image (`infra/Dockerfile`) needs:

```dockerfile
# api stage
 && go build -trimpath -ldflags="$LDF" -o /out/wfx-stepexec ./cmd/wfx-stepexec

# runtime stage, after /data is created and chowned (no users for the run uids)
RUN chmod 0700 /data
COPY --from=api /out/wfx-stepexec /usr/local/libexec/wfx-stepexec
RUN chown root:wfx /usr/local/libexec/wfx-stepexec \
 && chmod 4750 /usr/local/libexec/wfx-stepexec \
 && mkdir -p /var/lib/wfx-steps \
 && chown root:root /var/lib/wfx-steps \
 && chmod 0711 /var/lib/wfx-steps \
 && chmod 0711 /home/wfx /home/wfx/.local /home/wfx/.local/share \
 && chmod 0700 /home/wfx/.claude /home/wfx/.config /home/wfx/.local/share/opencode
```

If the #41 lines are already in the hosted Dockerfile, remove the `wfxstep` user and
group, the `addgroup wfx wfxstep`, and `/var/lib/wfx-stepshare`, and change
`/var/lib/wfx-steps` to `root:root 0711`.

The runtime must allow a setuid binary: no `no-new-privileges`, and keep `SETUID`,
`SETGID`, `CHOWN`, `FOWNER` and `DAC_OVERRIDE` (the helper hands a new run
directory over and reads the server's 0600 env file as root). Docker's defaults have
them. In Kubernetes that means
`allowPrivilegeEscalation: true` and those capabilities. The Helm chart in
`infra/helm` drops ALL, so organizations' steps are refused there until it changes.
`WFX_ADDR` must not be a loopback address.

An existing `/data` volume keeps its old mode. If the server refuses organizations'
steps with "is readable by the step user", run `chmod 0700` on it once.
`/var/lib/wfx-steps` needs a volume in hosted (`root:root 0711`), or a paused run
loses its workspace on redeploy.

## Running the container tests

They are Go tests in `apps/api/internal/engine/stepuid_*container_test.go`, behind
`//go:build linux && stepuid`. They run inside the server image as the container's
PID 1 and uid 10001, with a planted secret in that process's environment and in
`/data/secret.key`:

```sh
docker build -f infra/Dockerfile -t wfx-stepuid:server .
(cd apps/api && GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
   go test -c -tags stepuid -o /tmp/stepuid/engine.test ./internal/engine)   # amd64 on x86
printf 'FROM wfx-stepuid:server\nCOPY engine.test /usr/local/bin/engine.test\n' > /tmp/stepuid/Dockerfile
docker build -t wfx-stepuid:test /tmp/stepuid
docker run --rm -e WFX_STEPUID_IT=1 -e WFX_PLANTED_SECRET="planted-$(openssl rand -hex 12)" \
  --entrypoint /usr/local/bin/engine.test wfx-stepuid:test -test.run TestStepUID -test.v
```

`stepuid_container_test.go` uses only what the engine already had. Built against
the tree before #41 (and before #42, for the cross-run, listener and per-run temp dir
tests), the same tests show each leak.

## What it does not cover yet

- **One process can still reach every run: the server.** A compromise of
  `wfx-server` itself is a compromise of everything. That is the boundary, not a gap.
- **Network.** A step reaches anything the container can: other hosts, the metadata
  endpoint, internal services, and the server's public port. The API demands
  credentials, but nothing filters egress.
- **`/tmp` is shared.** There is no private mount namespace: that needs
  `CAP_SYS_ADMIN`, and Docker's default seccomp blocks `unshare`. What protects a
  run's files there is its own uid and gid plus umask 077 (0600), and `TMPDIR`,
  `TMP` and `TEMP` point at the run's own 0700 dir. A program that chmods its own
  `/tmp` file world-readable has published it. Names in `/tmp` are visible to every
  run.
- **Listeners a step opens** (an agent CLI's own local server, for example) are
  reachable by every other run on the machine. Port isolation would need network
  namespaces.
- **`webfetch` stays.** It fetches from the server process, from the same network
  position as a step's `curl`.
- **Same uid, same run.** A run's own concurrent steps share its uid. A step that
  times out or is cancelled kills all of them.
- **No passwd entry for run uids.** Most tools don't care, but some need a user
  name: ssh (`git clone` over ssh), `whoami`, and git's author identity without
  `user.name`. HTTPS clones work.
- **Agent CLIs** get `HOME` set to the workspace. Logins under `/home/wfx` are not
  theirs, which is correct for bring-your-own-key. ACP presets started through `npx`
  (claude, codex) are not on the allowlist. `devin` is refused.
- A uid whose `.step-uids.json` entry is lost (the server's work dir wiped) is only
  re-found through its run directory. Uids are never reused while any process of them
  runs.
- Every organization run makes a full `git bundle --all` of the project's checkout.
- Workers (`runs-on`) and remote runners do their own isolation. This covers the
  server's own runner only.
