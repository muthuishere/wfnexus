# The step user: an organization's steps do not run as the server

wfnexus-hosted #41. Code: `apps/api/internal/stepexec` (the rules),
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

**A second user.** `wfxstep`, uid/gid 10002, no login shell, no home. The server
user `wfx` is a member of group `wfxstep`. That membership is how the server reads
a step's results and deletes its files. It never works the other way round.

**A setuid helper, `wfx-stepexec`.** It is installed at
`/usr/local/libexec/wfx-stepexec` as `root:wfx 4750`, so only the server's group
can start it. It is written in Go and runs no shell. It does the following, in order:

1. Refuses unless it really is euid 0 (installed setuid, no `no_new_privs`) and its
   real uid is 10001.
2. Reads the step's environment from `--env-file` while still root. The file must be
   a regular file, not a symlink, owned by the caller's real uid, with no group or
   other bits, and with one link. It is checked by lstat before the open (so no fifo
   or device is ever opened) and by fstat after it. Under those rules the helper
   reads nothing the server could not read itself. Its own environment is never
   passed on; the child gets exactly the file's entries.
3. Checks the program. The path must be absolute and clean. Symlinks are resolved,
   and the resolved path must be on a compiled-in allowlist: bash, busybox (`/bin/sh`),
   git, and the agent CLIs the image installs. The resolved path is what gets
   executed, so swapping a symlink after the check changes nothing.
4. Checks the work dir. It must resolve to `/var/lib/wfx-steps/<run>[/...]`, and the
   run directory must be a real directory owned by 10002. `--workdir .` means the
   directory the helper was started in, held to the same rule.
5. Marks every fd above 2 close-on-exec (`close_range`).
6. Calls `setgroups([])`, then `setgid(10002)`, then `setuid(10002)`. Every return is
   checked. It then verifies that real, effective and saved uid and gid are all 10002,
   that there are no supplementary groups, and that `setuid(0)` fails.
7. Sets `PR_SET_NO_NEW_PRIVS` and checks that it stuck. Sets the parent-death signal.
   Then chdir as the step user, umask 007, and exec.

The target uid is a constant. No flag, environment variable or argument can name one.
Each refusal has its own exit code (210–230, `stepexec.Exit*`), and the server reports
the reason in words. Messages carry reasons, never values.

**Two processes, so a step can still be cancelled.** A process running as 10002
cannot be signalled by 10001, so an exec-in-place helper would make timeouts and
cancels useless. The helper therefore starts a child stage (itself again), which does
all of the above. The supervisor then drops to real uid 10001, effective uid 10002 and
saved uid 10001: the server can signal it, it can signal the step, and it holds no
root. It relays SIGTERM, SIGINT and the other signals to the step's process group,
and 2 s after the first one it kills the step's whole tree itself. It is a child
subreaper, so whatever the step forks (`setsid` included) is killed and reaped with
the step. It exits with the step's status.

**Where the work happens.** `/data` stays `0700 wfx`. The step root,
`/var/lib/wfx-steps`, is `root:wfxstep 0730`: the step user and the server can enter
it and create in it, but cannot list it. For an organization's run:

- `wfx-stepexec --init <run>` makes `/var/lib/wfx-steps/<run>`, mode `2770`, as the
  step user. The server's usual path, `$WFX_WORKDIR/<run>`, is a symlink to it, so
  the archive and the cleanup keep their paths.

**The rule for the server: it never writes, deletes or runs anything by path in a
directory the step user can write.** The step user can create, rename or replace any
entry in its run directory, so any server action there by path can be redirected,
for example to `/data`:

- The checkout is made by the step user. For `repo_path`, the server streams a
  `git bundle` of the project's checkout to the step user, who writes and clones it.
  A git worktree is not used, because its `.git` points back into `/data`.
  `isolate: false` is refused. For `repo_url`, the step user clones it, without any of
  the server's credentials. The workflow's own `files:` and a retried run's artifact
  are unpacked by the step user (busybox tar). Module call dirs are made by the step
  user.
- Story files and data files are the server's, in `/var/lib/wfx-stepshare/<run>`
  (`wfx:wfxstep 2750`). The step user may write a story file's contents but cannot
  create, rename or replace an entry there. They are filled while the directory is
  still private, and read back with `O_NOFOLLOW`, regular files only, never blocking.
- The server never runs git in an organization's workspace as itself. The step's diff,
  the run's archive, `rev-parse` and the restore of a retried run all go through the
  helper. Otherwise a planted `core.fsmonitor` or `diff.external` would execute as the
  server. This is decided on the path as given and on any link along it, so a checkout
  swapped for a link out of the step root is refused, not handed back to the server's
  git.
- An attachment a `send` step takes from the workspace is read by the step user and
  handed to the server as a private copy. The run's artifact is packed by the step
  user (busybox tar).
- The run directory is removed by the step user (`rm -rf` through the helper, which
  refuses a run directory that has become a link). Before this, a step that replaced
  its run directory with `ln -s /data` made the server empty `/data` at the end of the
  run.
- An organization's workflow may not `mount:` folders of the server: a read-only mount
  is a copy the server makes of anything it can read. The `devin` preset is not
  available to organizations, because its skills and prompt file are written into the
  workspace by the server.
- `${VAR}` in an organization's step `env:` resolves against its own env (the project's
  values, the run's facts, the file's own names), never the server's process
  environment.

**What runs through it.** Every step process of an organization's project:

- `run:` steps (`nodes.go`).
- Agent CLIs and ACP agents. The helper becomes the adapter's binary and the CLI
  follows `--` (`provider.go`). The kept-warm `claude` preset becomes one-shot
  `claude -p` for organizations.
- The agent's `bash` tool, through toolnexus' `BuiltinsConfig.Shell`. Its file tools
  (`read`, `write`, `edit`, ...) still run inside the server, confined to the workspace
  by canonical path (`ConfineToBaseDir`). That is NOT a uid boundary; see the open
  items below.

The decision is `projectIsolated` (`byok.go`), which fails closed. Default-tenant
projects, which include every project of a single-owner install, run exactly as
before.

**Fail closed.** If the helper is missing, is not `root:wfx 4750` setuid, or the
platform is not Linux, an organization's run is refused with the reason. The same
happens if `/data`, the secrets key or the database is readable by the step user, for
example a volume made from an older image where `/data` was 0755. Nothing ever falls
back to running as the server.

## Deploying it

The image (`infra/Dockerfile`) needs:

```dockerfile
# api stage
 && go build -trimpath -ldflags="$LDF" -o /out/wfx-stepexec ./cmd/wfx-stepexec

# runtime stage, after `adduser -D -u 10001 wfx`
RUN addgroup -g 10002 wfxstep \
 && adduser -D -H -h /nonexistent -s /sbin/nologin -u 10002 -G wfxstep wfxstep \
 && addgroup wfx wfxstep

# after /data is created and chowned
RUN chmod 0700 /data
COPY --from=api /out/wfx-stepexec /usr/local/libexec/wfx-stepexec
RUN chown root:wfx /usr/local/libexec/wfx-stepexec \
 && chmod 4750 /usr/local/libexec/wfx-stepexec \
 && mkdir -p /var/lib/wfx-steps /var/lib/wfx-stepshare \
 && chown root:wfxstep /var/lib/wfx-steps \
 && chmod 0730 /var/lib/wfx-steps \
 && chown wfx:wfxstep /var/lib/wfx-stepshare \
 && chmod 2750 /var/lib/wfx-stepshare \
 && chmod 0711 /home/wfx /home/wfx/.local /home/wfx/.local/share \
 && chmod 0700 /home/wfx/.claude /home/wfx/.config /home/wfx/.local/share/opencode
```

The runtime must allow a setuid binary to work:

- Docker/compose: no `--security-opt no-new-privileges`, and keep the default
  `SETUID` and `SETGID` capabilities. `cap_drop: [ALL]` breaks it.
- Kubernetes: `allowPrivilegeEscalation: true`, and add `SETUID` and `SETGID`
  capabilities. The Helm chart in `infra/helm` sets `allowPrivilegeEscalation: false`
  and drops ALL. Under it, organizations' steps are refused, which is correct and
  closed, until those values change.

An existing `/data` volume keeps its old mode. If the server refuses organizations'
steps with "is readable by the step user", run `chmod 0700` on the volume's root once.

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

`stepuid_container_test.go` uses only what the engine had before #41. Built against
the old tree, the same tests show the leak.

## What it does not cover yet

- **The agent's file tools run as the server.** `read`, `write`, `edit` and
  `apply_patch` are toolnexus built-ins inside `wfx-server`. They are confined to the
  workspace by canonical path, but that is a check and then an open. Any process of
  the step user (this run's or another organization's) can swap a path component for
  a link between the two. The result is a read of `/data/secret.key` returned to the
  model, or a write of model-chosen content anywhere the server can write. Closing
  this needs those tools re-implemented to run through the helper, or withheld from
  organizations' steps. **This is the largest open item.**

- **Every organization shares uid 10002.** One organization's step can read another's
  `/proc/<pid>/environ` (the other's project keys) and its run directory while both
  run, and can signal it. The run root is not listable, but `/proc/<pid>/cwd` names
  the other directory. A 10002 process that outlives its step (see the cancel item
  below) can read every later organization's step environment. Closing this needs a
  uid per tenant (or per run) or user namespaces. **This is the second open item that
  keeps the gate partly open.**
- `/tmp` is shared, world-writable and sticky, between all step processes.
- Network: a step can reach anything the container can, including the server on
  127.0.0.1 and any internal service (Postgres, S3, the metadata endpoint).
- The agent's in-process file tools (`read`, `write`, `edit`, ...) still run as the
  server, confined by canonical path only. Files they create are owned by 10001,
  readable but not writable by the step.
- Agent CLIs get `HOME` set to the workspace. Logins kept under `/home/wfx` are not
  theirs, which is correct for bring-your-own-key. The `devin` preset passes its
  prompt by a 0600 file the adapter makes as the server, which the step user cannot
  read. ACP presets that start through `npx` (claude, codex) are not on the allowlist.
- A run directory that a step moved aside (`mv <run> <run>.x`) is left behind; nothing
  sweeps the step root yet.
- The server's git in a checkout swapped for a link out of the step root is refused
  by the helper. Before that, git's own `safe.directory` ownership check was the only
  guard: the container test for it passes on the old code too.
- Cancel: a `run:` step and the agent `bash` tool send the supervisor SIGTERM first,
  and the supervisor kills and reaps the whole tree. An agent CLI cancelled by the
  adapter (`CommandContext`) and an ACP agent's `Close` SIGKILL the supervisor at
  once. Only its direct child dies with it (parent-death signal). Anything that child
  forked survives as a 10002 process.
- `/var/lib/wfx-steps` and `/var/lib/wfx-stepshare` are on the container layer. A
  redeploy loses the workspace of an organization run that is paused for approval.
  Hosted needs volumes there, with the same owners and modes.
- Volumes that already exist for `~/.claude`, `~/.config` and opencode keep their old
  mode (0755). The gate checks only `/data`, the key and the database.
- Every organization run makes a full `git bundle --all` of the project's checkout.
- Workers (`runs-on`) and remote runners do their own isolation. This covers the
  server's own runner only.
