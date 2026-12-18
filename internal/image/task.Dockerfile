# The task layer: atelier's task image is the published base image
# (ghcr.io/andreujuanc/atelier-base, the repo Dockerfile's "base" stage:
# git, the Docker CLI, Node.js and everyday tools, no user) plus this: the
# user running atl and the agent CLIs ("harnesses") sessions run. It is
# built for that user, so that paths inside the containers match the host
# (git worktrees store absolute paths), and with no build context: atl has
# this file built in (`atl image build`, internal/image).
#
#   docker build -t atelier-task --build-arg BASE=<base image> \
#     --build-arg USERNAME=$(whoami) --build-arg UID=$(id -u) --build-arg GID=$(id -g) \
#     [--build-arg INSTALL_ANTIGRAVITY=1] - < internal/image/task.Dockerfile
#
# BASE has no default: atl passes the base it was released with (pinned by
# digest), a dev build atelier-base (./build-images builds it).
ARG BASE
FROM ${BASE}

# atl's task image (`atl image build` replaces only images with this label,
# unless --force).
LABEL dev.atelier.task-layer=1

# The user running atl: task containers run as it. First, so that a user
# the base cannot have fails before the big downloads below. Its name must
# be free in the base or already have its UID (a host user named like a
# system account, e.g. daemon, is refused), and its UID free or already
# its own. Its primary group is the base's group of GID if there is one
# (only the number matters: macOS's staff, GID 20, is Debian's dialout),
# else a new one named after the user (atl-<GID> if the base has a group of
# that name already).
ARG USERNAME=atelier
ARG UID=1000
ARG GID=1000
RUN have="$(getent passwd "$USERNAME" | cut -d: -f3)" \
    && { [ -z "$have" ] || [ "$have" = "$UID" ] \
        || { echo "the base image has a user $USERNAME with UID $have, not $UID: run atl as a user whose name is not a system account's" >&2; exit 1; }; } \
    && owner="$(getent passwd "$UID" | cut -d: -f1)" \
    && { [ -z "$owner" ] || [ "$owner" = "$USERNAME" ] \
        || { echo "UID $UID is the base image's user $owner: run atl as a user with another UID" >&2; exit 1; }; } \
    && { getent group "$GID" > /dev/null \
        || if getent group "$USERNAME" > /dev/null; then groupadd -g "$GID" "atl-$GID"; else groupadd -g "$GID" "$USERNAME"; fi; } \
    && { [ -n "$have" ] || useradd -m -u "$UID" -g "$GID" -s /bin/bash "$USERNAME"; }

# Antigravity CLI (agy), opt-in (INSTALL_ANTIGRAVITY=1: `atl image build
# --agents antigravity`): the latest release for the platform per Google's
# release manifest (it offers no other: no version pinning), checked
# against the manifest's SHA-512, into /usr/local/bin. About 265 MB. It
# does not update itself in a task container (atl sets
# AGY_CLI_DISABLE_AUTO_UPDATE there): rebuild for a new release. The
# SHA-512 comes from the same server as the release's URL, so it only
# checks the download's integrity in transit, not who made it.
#
# ANTIGRAVITY_VERSION is the cache key of this layer: Docker caches it by
# its command and build args, never by what the manifest says, so without a
# new value a rebuild keeps the release it installed first. atl image build
# passes the manifest's current version; when set, the manifest must still
# name it (the build fails otherwise: it cannot install an older one).
# Empty, the layer is cached until a build with --no-cache. The version is
# the first "version" of the manifest (one with other characters is none;
# atl's Go port, image.AgyVersion, is tested against this pipeline); a
# manifest without one fails the build.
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

# Claude Code (INSTALL_CLAUDE=1, the default), with Anthropic's installer,
# as the user: one binary of about 400 MB in ~/.local/share/claude/versions,
# linked from ~/.local/bin/claude (the installer deletes its download; no
# second copy is left). What it writes besides (~/.claude.json with a
# machine ID, its backup, empty cache dirs) goes: task sessions use their
# own config dir ($CLAUDE_CONFIG_DIR). Docker caches this layer like any
# other: CLAUDE_REFRESH (any new value; `atl image build --update` passes
# the time) makes a rebuild fetch the current release.
USER $USERNAME
ARG INSTALL_CLAUDE=1
ARG CLAUDE_REFRESH=
RUN case "$INSTALL_CLAUDE" in 0) exit 0 ;; 1) ;; *) echo "INSTALL_CLAUDE must be 0 or 1" >&2; exit 1 ;; esac \
    && echo "installing Claude Code (refresh: ${CLAUDE_REFRESH:-none})" \
    && curl -fsSL https://claude.ai/install.sh -o /tmp/claude-install.sh \
    && bash /tmp/claude-install.sh \
    && rm /tmp/claude-install.sh \
    && rm -rf "$HOME/.claude.json" "$HOME/.claude/backups" "$HOME/.cache/claude" \
    && "$HOME/.local/bin/claude" --version

# Claude Code's bin, and the ordinary user's npm install -g, in ~/.local.
# corepack fetches pnpm or yarn without asking first (no one may be there
# to answer).
ENV PATH=/home/$USERNAME/.local/bin:$PATH \
    NPM_CONFIG_PREFIX=/home/$USERNAME/.local \
    COREPACK_ENABLE_DOWNLOAD_PROMPT=0
WORKDIR /home/$USERNAME
CMD ["bash", "-l"]

# The workspace whose own image this is (atelier-task-<workspace>; empty
# for the shared atelier-task or a [sandbox] image). Last, so that every
# layer above is the same for workspaces with the same harnesses (they
# share Docker's layer cache); atl finds the old images of a workspace by
# it, to remove them (docs/sandbox.md).
ARG WORKSPACE=
LABEL dev.atelier.workspace="${WORKSPACE}"
