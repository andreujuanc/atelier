# atelier's two images, built from one file. Build them with your host user so
# that paths inside the containers match the host (git worktrees store
# absolute paths). ./build-images builds both, as follows.
#
# The default task image: what a task's sessions run in (the sandbox, on
# unless ATL_SANDBOX=off). atl on the host needs only this one.
# claude, git, docker CLI/compose, Node.js LTS with npm and corepack, and
# everyday tools. No other language: a project brings its own in its image,
# or a task installs it. No atl (it is mounted into task containers) and no
# tmux.
#
#   docker build --target task -t atelier-task \
#     --build-arg USERNAME=$(whoami) --build-arg UID=$(id -u) --build-arg GID=$(id -g) .
#
# The box (the last stage, so the default target), optional: atl + claude +
# tmux + git + gh + docker CLI/compose, to run atl itself in a container
# (the older way; README "Install on the host" is the primary one).
#
#   docker build -t atelier \
#     --build-arg USERNAME=$(whoami) --build-arg UID=$(id -u) --build-arg GID=$(id -g) .
#
# Docker's legacy builder (DOCKER_BUILDKIT=0) builds every stage up to the
# target, so building the box builds the task stage too (cached afterwards);
# BuildKit skips it.

# The atl binary, static (README "Install on the host" copies it out of this
# stage: docker build --target build -t atl-build .).
FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -buildmode=exe -trimpath -ldflags="-s -w" -o /out/atl ./cmd/atl

# What both images have: git, ssh client, the Docker CLI, the user and
# Claude Code; with INSTALL_ANTIGRAVITY=1, the Antigravity CLI too.
FROM debian:trixie-slim AS base
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl git less openssh-client gnupg \
    && rm -rf /var/lib/apt/lists/*

# Docker CLI + compose plugin (talks to the host daemon, or a task's gate,
# through a socket; no daemon here).
RUN install -m 0755 -d /etc/apt/keyrings \
    && curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc \
    && echo "deb [signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian $(. /etc/os-release && echo "$VERSION_CODENAME") stable" \
        > /etc/apt/sources.list.d/docker.list \
    && apt-get update && apt-get install -y --no-install-recommends docker-ce-cli docker-compose-plugin \
    && rm -rf /var/lib/apt/lists/*

# Antigravity CLI (agy), opt-in (build-images --with-antigravity): the
# latest release for the platform per Google's release manifest (it offers
# no other: no version pinning), checked against the manifest's SHA-512,
# into /usr/local/bin. About 265 MB. It does not update itself in a task
# container (atl sets AGY_CLI_DISABLE_AUTO_UPDATE there): rebuild for a new
# release. The SHA-512 comes from the same server as the release's URL, so
# it only checks the download's integrity in transit, not who made it.
#
# ANTIGRAVITY_VERSION is the cache key of this layer: Docker caches it by
# its command and build args, never by what the manifest says, so without a
# new value a rebuild keeps the release it installed first. build-images
# --with-antigravity passes the manifest's current version; when set, the
# manifest must still name it (the build fails otherwise: it cannot install
# an older one). Empty, the layer is cached until a build with --no-cache.
# The version is read as build-images reads it, by the very same pipeline
# (the first "version" of the manifest; one with other characters is none);
# a manifest without one fails the build.
ARG INSTALL_ANTIGRAVITY=0
ARG ANTIGRAVITY_VERSION=
RUN case "$INSTALL_ANTIGRAVITY" in 0) exit 0 ;; 1) ;; *) echo "INSTALL_ANTIGRAVITY must be 0 or 1" >&2; exit 1 ;; esac \
    && arch="$(dpkg --print-architecture)" \
    && case "$arch" in amd64 | arm64) ;; *) echo "no Antigravity CLI build for $arch" >&2; exit 1 ;; esac \
    && curl -fsSL "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_$arch.json" -o /tmp/agy.json \
    && url="$(sed -n 's/.*"url"[[:space:]]*:[[:space:]]*"\(https:[^"]*\.tar\.gz\)".*/\1/p' /tmp/agy.json)" \
    && sha="$(sed -n 's/.*"sha512"[[:space:]]*:[[:space:]]*"\([0-9a-f]\{128\}\)".*/\1/p' /tmp/agy.json)" \
    && version="$(cat /tmp/agy.json | tr ',{}' '\n\n\n' | sed -n 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"\([0-9A-Za-z._+-]*\)"[[:space:]]*$/\1/p' | head -n 1)" \
    && { [ -n "$url" ] && [ -n "$sha" ] && [ -n "$version" ] || { echo "unexpected Antigravity CLI manifest:" >&2; cat /tmp/agy.json >&2; exit 1; }; } \
    && { [ -z "$ANTIGRAVITY_VERSION" ] || [ "$version" = "$ANTIGRAVITY_VERSION" ] \
        || { echo "the Antigravity CLI manifest has version '$version', not ANTIGRAVITY_VERSION=$ANTIGRAVITY_VERSION (it offers only its latest)" >&2; exit 1; }; } \
    && curl -fsSL "$url" -o /tmp/agy.tar.gz \
    && echo "$sha  /tmp/agy.tar.gz" | sha512sum -c - \
    && tar -xzf /tmp/agy.tar.gz -C /usr/local/bin --no-same-owner antigravity \
    && chmod 0755 /usr/local/bin/antigravity \
    && ln -sf antigravity /usr/local/bin/agy \
    && rm /tmp/agy.json /tmp/agy.tar.gz

# UTF-8 everywhere, otherwise tmux replaces Claude's logo and box characters.
ENV LANG=C.UTF-8

ARG USERNAME=atelier
ARG UID=1000
ARG GID=1000
RUN (getent group "$GID" || groupadd -g "$GID" "$USERNAME") \
    && useradd -m -u "$UID" -g "$GID" -s /bin/bash "$USERNAME"

USER $USERNAME
RUN curl -fsSL https://claude.ai/install.sh -o /tmp/claude-install.sh \
    && bash /tmp/claude-install.sh \
    && rm /tmp/claude-install.sh
ENV PATH=/home/$USERNAME/.local/bin:$PATH
WORKDIR /home/$USERNAME

# The default task image: lean on purpose. Languages other than Node.js come
# from a project's own image (e.g. FROM atelier-task) or are installed in the
# task.
FROM base AS task
USER root
RUN apt-get update && apt-get install -y --no-install-recommends \
        jq ripgrep unzip zip xz-utils procps \
        libatomic1 \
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

# The ordinary user's npm install -g goes into ~/.local (its bin is on PATH
# already, for Claude Code). corepack fetches pnpm or yarn without asking
# first (no one may be there to answer).
ARG USERNAME=atelier
ENV NPM_CONFIG_PREFIX=/home/$USERNAME/.local \
    COREPACK_ENABLE_DOWNLOAD_PROMPT=0
USER $USERNAME
CMD ["bash", "-l"]

# The box: atl, tmux, gh.
FROM base AS box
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

ARG USERNAME=atelier
USER $USERNAME
RUN mkdir -p "$HOME/.local/share/atelier" "$HOME/.local/state/atelier"
ENV CLAUDE_CONFIG_DIR=/home/$USERNAME/.claude
# A plain shell, not tmux: atl must run outside tmux so opening a task
# attaches (not switch-client) and Ctrl-q's detach returns to the TUI
# instead of detaching the container's main tmux client and exiting.
CMD ["bash", "-l"]
