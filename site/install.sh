#!/bin/sh
# atelier (atl) installer: https://github.com/andreujuanc/atelier
#
#   curl -fsSL https://andreujuanc.github.io/atelier/install.sh | sh
#
# What it does
#   1. Resolves the release tag: $ATL_VERSION if set, else the latest release.
#   2. Downloads atl-linux-<arch>, SHA256SUMS and SHA256SUMS.sig from that
#      GitHub release, and the release public key from the repo at that tag.
#   3. Verifies the signature of SHA256SUMS with openssl, then the binary's
#      checksum with sha256sum, exactly as the README's "Install on the host"
#      step 1 does. Any failure aborts; nothing is installed unverified.
#   4. Installs the binary with mode 0755 as $ATL_INSTALL_DIR/atl.
#
# Environment
#   ATL_VERSION      release tag to install (e.g. v0.1.7); default: latest
#   ATL_INSTALL_DIR  install directory; default: $HOME/.local/bin
#
# Requirements: Linux (amd64 or arm64), curl, sha256sum, openssl >= 3.
#
# Trust note
#   The release key is fetched from the same GitHub repository as the release,
#   so this protects against corrupted or swapped release files, not against a
#   compromised repository. To check the release against the key in your own
#   clone instead, follow the README:
#   https://github.com/andreujuanc/atelier#install-on-the-host
#   After install, `atl update` verifies new releases against the key built
#   into atl itself.
#
# The whole script runs from `main` on the last line, so a truncated download
# does nothing.

set -eu

REPO=andreujuanc/atelier
GH=https://github.com/$REPO
RAW=https://raw.githubusercontent.com/$REPO

say() { for l in "$@"; do printf '%s\n' "$l"; done; }
err() { printf 'atl install: error: %s\n' "$*" >&2; exit 1; }

fetch() { # url dest
	curl --proto '=https' --tlsv1.2 -fsSL --retry 2 -o "$2" "$1" || err "download failed: $1"
}

need() {
	command -v "$1" >/dev/null 2>&1 || err "$1 is required but was not found on PATH (verification cannot be skipped)"
}

main() {
	[ "$(uname -s)" = Linux ] || err "atl runs on Linux only (this is $(uname -s))"
	case "$(uname -m)" in
		x86_64 | amd64) arch=amd64 ;;
		aarch64 | arm64) arch=arm64 ;;
		*) err "unsupported architecture: $(uname -m) (atl ships linux amd64 and arm64)" ;;
	esac

	need curl
	need sha256sum
	need openssl
	need install
	need mktemp
	ossl=$(openssl version 2>/dev/null || true)
	case "$ossl" in
		"OpenSSL "[3-9].* | "OpenSSL "[1-9][0-9].*) ;;
		*) err "openssl >= 3 is required to verify the release signature (found: ${ossl:-unknown})" ;;
	esac

	if [ -n "${ATL_VERSION:-}" ]; then
		tag=$ATL_VERSION
	else
		# No pipe: sh has no pipefail, so only curl's own status says it failed.
		url=$(curl --proto '=https' --tlsv1.2 -fsS -o /dev/null -w '%{redirect_url}' "$GH/releases/latest") ||
			err "could not resolve the latest release"
		tag=${url##*/tag/}
	fi
	[ -n "$tag" ] || err "could not resolve the latest release tag"
	case "$tag" in
		*[!A-Za-z0-9._-]*) err "unexpected release tag: $tag" ;;
	esac

	dir=${ATL_INSTALL_DIR:-$HOME/.local/bin}
	case "$dir" in
		/*) ;;
		*) dir=$PWD/$dir ;; # the work below runs in a temp dir
	esac
	bin=atl-linux-$arch

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	cd "$tmp"

	say "atl install: release $tag, linux/$arch"
	for f in "$bin" SHA256SUMS SHA256SUMS.sig; do
		fetch "$GH/releases/download/$tag/$f" "$f"
	done
	fetch "$RAW/$tag/internal/update/release-key.pub" release-key.pub

	# 1. signature over "atelier release <tag>\n" + SHA256SUMS (as in the README)
	{ printf 'atelier release %s\n' "$tag"; cat SHA256SUMS; } >signed
	if ! out=$(openssl pkeyutl -verify -pubin -inkey release-key.pub -rawin -in signed -sigfile SHA256SUMS.sig 2>&1); then
		printf '%s\n' "$out" >&2
		err "signature verification FAILED for SHA256SUMS of $tag; nothing installed"
	fi
	case "$out" in
		*"Signature Verified Successfully"*) say "  signature: $out" ;;
		*) printf '%s\n' "$out" >&2; err "unexpected openssl output; nothing installed" ;;
	esac

	# 2. checksum; --ignore-missing would pass on an empty match, so require our
	# line, in text ("<hash>  name") or binary ("<hash> *name") form
	grep -Eq "^[0-9a-f]{64} [ *]$bin\$" SHA256SUMS || err "$bin is not listed in SHA256SUMS; nothing installed"
	if ! sums=$(sha256sum --check --ignore-missing SHA256SUMS 2>&1); then
		printf '%s\n' "$sums" >&2
		err "checksum verification FAILED for $bin; nothing installed"
	fi
	printf '%s\n' "$sums" | grep -qx "$bin: OK" || { printf '%s\n' "$sums" >&2; err "checksum of $bin not confirmed; nothing installed"; }
	say "  checksum:  $bin: OK"

	mkdir -p "$dir"
	install -m 0755 "$bin" "$dir/atl"
	say "atl install: installed $dir/atl"
	say "  $("$dir/atl" version 2>&1 || echo 'atl version failed')"

	case ":$PATH:" in
		*":$dir:"*) ;;
		*) say "" "warning: $dir is not on your PATH. Add it, e.g.:" "  export PATH=\"$dir:\$PATH\"" ;;
	esac

	say "" "Next steps:" \
		"  atl workspace new work --repos ~/src/work   # where your git clones live" \
		"  atl image build                              # task image: Claude Code, Antigravity, or both" \
		"  atl harness login claude                     # log the agent in (or: antigravity), once per workspace" \
		"  atl doctor                                   # checks everything, says what to fix" \
		"  atl                                          # the TUI" \
		"" "Requirements and details: $GH#install-on-the-host"
}

main "$@"
