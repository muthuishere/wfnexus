# The platform: API, engine and the built UI in one image.
#
# It is one binary and a static bundle, so the image is a scratch-adjacent
# runtime rather than a toolchain. Postgres and S3 are its only dependencies
# and both are configured by environment variable.

# ---- the UI bundle --------------------------------------------------------
FROM node:24-alpine AS ui
WORKDIR /ui
COPY apps/ui/package*.json ./
RUN npm ci
COPY apps/ui ./
RUN npm run build

# ---- the server -----------------------------------------------------------
FROM golang:1.26.11-alpine AS api
WORKDIR /src
RUN apk add --no-cache git
COPY apps/api/go.mod apps/api/go.sum ./
RUN go mod download
COPY apps/api ./
# Static, so the runtime image needs no libc and the same binary runs anywhere.
ENV CGO_ENABLED=0
# The same stamp the release binaries get (Taskfile LDFLAGS). .git is not in
# the build context, so the release passes these as build args; an image built
# without them reports "dev", which is true of it.
ARG VERSION=""
ARG COMMIT=""
ARG DATE=""
RUN BI=github.com/muthuishere/wfnexus/apps/api/internal/buildinfo \
 && LDF="-s -w -X $BI.Version=$VERSION -X $BI.Commit=$COMMIT -X $BI.Date=$DATE" \
 && go build -trimpath -ldflags="$LDF" -o /out/wfx-server . \
 && go build -trimpath -ldflags="$LDF" -o /out/wfx ./cmd/wfx \
 && go build -trimpath -ldflags="$LDF" -o /out/wfx-runner ./cmd/wfx-runner \
 && go build -trimpath -ldflags="$LDF" -o /out/wfx-stepexec ./cmd/wfx-stepexec

# ---- what actually ships --------------------------------------------------
FROM alpine:3.21
# git is not optional: a project is a repository, and the platform clones it.
# The shells are what a `run:` step executes with. node/npm are there for the
# one agent CLI the image carries (below). python3 is a runtime, not a single
# binary, so it is baked here rather than carried.
RUN apk add --no-cache git bash curl ca-certificates tzdata nodejs npm python3 \
 && adduser -D -u 10001 wfx
# An organization's steps run as wfxstep (10002), never as the server (wfx,
# 10001): run as the server, a step reads /proc/<server>/environ, the
# secrets key and the database. No login shell, no home. wfx is in its group,
# which is how the server reads a step's results and removes its files.
# (docs/step-user.md; apps/api/internal/stepexec)
RUN addgroup -g 10002 wfxstep \
 && adduser -D -H -h /nonexistent -s /sbin/nologin -u 10002 -G wfxstep wfxstep \
 && addgroup wfx wfxstep

# opencode, so the default provider (opencode) runs IN this container. Its
# free models (opencode Zen, `wfx models opencode-acp --free`) need no key and
# no login; a paid provider is `docker compose exec wfx-server opencode auth
# login`, kept on the opencode volume. Pinned: an agent CLI that moves under a
# running install changes what every step does. Checked on musl/arm64 and amd64.
ARG OPENCODE_VERSION=1.18.30
RUN npm install -g "opencode-ai@${OPENCODE_VERSION}" && npm cache clean --force \
 && opencode --version

# carry restores this container's tools (gh, jq, rg, ...) and config from an
# S3 bucket before the server starts. Without CARRY_REPO it just runs the
# command, so the image behaves the same with no bucket.
COPY --from=ghcr.io/muthuishere/carry:0.1.1 /carry /usr/local/bin/carry

# Agent CLIs need a runtime (node, a vendor installer), so they stay baked in,
# from ONE table: the installer allowlist in
# apps/api/internal/engine/installers.go, which `wfx-runner setup` also uses.
# Opt in with
#   docker compose build --build-arg AGENT_TOOLS="claude devin codex"
# (or WFX_AGENT_TOOLS in .env). Any name not in the table fails the build.
ARG AGENT_TOOLS=""
COPY --from=api /out/wfx-runner /usr/local/bin/
RUN wfx-runner tools --system ${AGENT_TOOLS} && npm cache clean --force
# Vendor installers (claude, devin) put binaries in ~/.local/bin, so it is on
# PATH and the dirs exist owned by wfx before the volume mounts over them.
ENV PATH=/home/wfx/.local/bin:$PATH
RUN mkdir -p /home/wfx/.local/bin && chown -R wfx /home/wfx
USER wfx
RUN wfx-runner tools --user ${AGENT_TOOLS} && wfx-runner tools --check ${AGENT_TOOLS}
USER root

WORKDIR /app
COPY --from=api /out/wfx-server /out/wfx /usr/local/bin/
COPY --from=ui /ui/dist /app/ui
COPY workflows /app/workflows
# The templates people copy and the skills a step (and `wfx install --skills`)
# loads. Without them a fresh container boots with nothing in it.
COPY templates /app/templates
# The preinstalled modules (apl).
COPY modules /app/modules
COPY skills /app/skills
COPY registries.json /app/registries.json
# `server` is STATED, not inherited: the no-config default is `local` (sqlite
# and a folder) so a downloaded binary boots on its own. This image IS the
# deployed server, and it must keep getting postgres + s3 whatever the default
# does next.
#
# The secrets key lives on the /data volume: its default is under $HOME, which
# a recreated container loses — and with it every value in the env store.
ENV WFX_MODE=server \
    WFX_ADDR=:8090 \
    WFX_UI_DIR=/app/ui \
    WFX_WORKFLOWS_DIR=/app/workflows \
    WFX_TEMPLATES_DIR=/app/templates \
    WFX_MODULES_DIR=/app/modules \
    WFX_SKILLS_DIR=/app/skills \
    WFX_REGISTRIES=/app/registries.json \
    WFX_WORKDIR=/data/runs \
    WFX_SECRET_KEY_PATH=/data/secret.key
# The opencode dirs exist in the image and belong to wfx, so a named volume
# mounted over them inherits that ownership instead of arriving root-owned.
RUN mkdir -p /data /home/wfx/.local/share/opencode /home/wfx/.config/opencode /home/wfx/.claude \
 && chown -R wfx /data /app /home/wfx \
 && chmod 0700 /data
# The step user's side (stepexec): the setuid helper only the server's group
# may run; the root of every organization run directory — enter and create,
# never list; and the server's own share root, which the step user may read
# but never write (story and data files). The server refuses organization
# steps when /data is readable by the step user, or any of this is not
# exactly so.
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
USER wfx
EXPOSE 8090
HEALTHCHECK --interval=30s --timeout=3s --start-period=20s \
  CMD wget -qO- http://127.0.0.1:8090/api/health || exit 1
ENTRYPOINT ["carry", "run", "--", "wfx-server"]
