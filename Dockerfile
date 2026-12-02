# atelier's images. ./build-images builds them from a checkout (README
# "Custom and development images"); `atl image build` builds the task image
# without one, on the published base image.
#
# base: the published base image, ghcr.io/andreujuanc/atelier-base
#   (linux/amd64 and linux/arm64, built and pushed by each release,
#   .github/workflows/release.yml): git, ssh client, the Docker CLI and
#   compose, Node.js with npm and corepack, everyday tools. No user and no
#   agent CLI: those are the task layer's (internal/image/task.Dockerfile),
#   which `atl image build` builds on it for the user running atl. No other
#   language: a project brings its own in its image, or a task installs it.
#   No atl (it is mounted into task containers) and no tmux.
#
#   docker build --target base -t atelier-base .
#
# The task image (what a task's sessions run in) is the task layer on the
# base, built with no context (build-images does this):
#
#   docker build -t atelier-task --build-arg BASE=atelier-base \
#     --build-arg USERNAME=$(whoami) --build-arg UID=$(id -u) --build-arg GID=$(id -g) \
#     - < internal/image/task.Dockerfile
#
# The box (the last stage, so the default target), optional: the task image
# (TASK_IMAGE, default atelier-task: build it first) + atl + tmux + gh, to
# run atl itself in a container (the older way; README "Install" is the
# primary one).
#
#   docker build -t atelier --build-arg TASK_IMAGE=atelier-task \
#     --build-arg USERNAME=$(whoami) .
#
# Docker's legacy builder (DOCKER_BUILDKIT=0) builds every stage up to the
# target, so building the box builds the base stage too (cached
# afterwards); BuildKit skips it.
ARG TASK_IMAGE=atelier-task

# The atl binary, static (README "Install on the host" copies it out of this
# stage: docker build --target build -t atl-build .).
FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -buildmode=exe -trimpath -ldflags="-s -w" -o /out/atl ./cmd/atl

# The published base image: everything of the task image but the user and
# the agent CLIs. It must work for any user (the task layer adds one).
FROM debian:trixie-slim AS base
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl git less openssh-client \
        jq ripgrep unzip zip xz-utils procps \
        libatomic1 \
    && rm -rf /var/lib/apt/lists/*

# Docker CLI + compose plugin (talks to the host daemon, or a task's gate,
# through a socket; no daemon here). apt reads the ASCII-armored key itself
# (signed-by a .asc file): no gnupg.
RUN install -m 0755 -d /etc/apt/keyrings \
    && curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc \
    && echo "deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian $(. /etc/os-release && echo "$VERSION_CODENAME") stable" \
        > /etc/apt/sources.list.d/docker.list \
    && apt-get update && apt-get install -y --no-install-recommends docker-ce-cli docker-compose-plugin \
    && rm -rf /var/lib/apt/lists/*

# Node.js (the newest release of the current LTS line) from nodejs.org, with
# npm, checked against the release's SHASUMS256.txt, into /usr/local (it
# needs libatomic1, above), without its C headers (only native addons need
# them, and those need a compiler and python3 too, which this image has not).
# Not NodeSource's package: it depends on python3. corepack (no longer shipped
# with Node.js) from npm, its yarn and pnpm shims enabled.
ARG NODE_MAJOR=26
RUN arch="$(dpkg --print-architecture)" \
    && case "$arch" in amd64) arch=x64 ;; arm64) arch=arm64 ;; *) echo "no Node.js build for $arch" >&2; exit 1 ;; esac \
    && url="https://nodejs.org/dist/latest-v$NODE_MAJOR.x" \
    && curl -fsSL "$url/SHASUMS256.txt" -o /tmp/SHASUMS256.txt \
    && file="$(grep -oE "node-v$NODE_MAJOR\.[0-9.]+-linux-$arch\.tar\.xz$" /tmp/SHASUMS256.txt)" \
    && curl -fsSL "$url/$file" -o "/tmp/$file" \
    && (cd /tmp && grep "  $file\$" SHASUMS256.txt | sha256sum -c -) \
    && tar -xJf "/tmp/$file" -C /usr/local --strip-components=1 --no-same-owner \
        --anchored --no-wildcards-match-slash \
        --exclude='node-v*/include' --exclude='node-v*/CHANGELOG.md' --exclude='node-v*/README.md' \
    && mkdir -p /usr/local/share/doc/node && mv /usr/local/LICENSE /usr/local/share/doc/node/ \
    && rm "/tmp/$file" /tmp/SHASUMS256.txt \
    && (command -v corepack > /dev/null || npm install -g corepack) \
    && corepack enable \
    && npm cache clean --force

# UTF-8 everywhere, otherwise tmux replaces Claude's logo and box characters.
ENV LANG=C.UTF-8

# The box: the task image (its user and agent CLIs) + atl, tmux, gh.
FROM ${TASK_IMAGE} AS box
USER root
RUN apt-get update && apt-get install -y --no-install-recommends \
        tmux gh ncurses-term \
    && rm -rf /var/lib/apt/lists/*

# Keep tmux out of the way: no status bar, mouse scrolling, Ctrl-q returns to atl.
# The same settings atl writes for a tmux server of its own (internal/tmux
# ServerConfig, <workspace>/state/tmux.conf): keep the two in step. This file
# applies to tmux's default server (tmux_socket = "default").
RUN printf '%s\n' \
        'set -g status off' \
        'set -g mouse on' \
        'set -g escape-time 10' \
        'bind -n C-q detach-client' \
        'set -g default-terminal "tmux-256color"' \
        'set -as terminal-features ",*:RGB"' \
        > /etc/tmux.conf

COPY --from=build /out/atl /usr/local/bin/atl

# The task image's user (its USERNAME build arg: the same).
ARG USERNAME=atelier
USER $USERNAME
RUN mkdir -p "$HOME/.claude" "$HOME/.local/share/atelier" "$HOME/.local/state/atelier"
ENV CLAUDE_CONFIG_DIR=/home/$USERNAME/.claude
# A plain shell, not tmux: atl must run outside tmux so opening a task
# attaches (not switch-client) and Ctrl-q's detach returns to the TUI
# instead of detaching the container's main tmux client and exiting.
CMD ["bash", "-l"]
