#!/bin/sh
# atelier (atl) installer: https://github.com/andreujuanc/atelier
#
#   curl -fsSL https://andreujuanc.github.io/atelier/install.sh | sh
#
# What it does
#   1. Resolves the release tag: $ATL_VERSION if set, else the latest release.
#   2. Downloads atl-<os>-<arch> (on macOS also atl-linux-arm64, the companion
#      task containers run), SHA256SUMS and SHA256SUMS.sig from that GitHub
#      release, and the release public key from the repo at that tag.
#   3. Verifies the signature of SHA256SUMS with openssl, then each binary's
#      checksum, exactly as the README's "Install on the host" step 1 does.
#      Any failure aborts; nothing is installed unverified.
#   4. Installs the binary with mode 0755 as $ATL_INSTALL_DIR/atl; on macOS
#      then the companion, as lib/atl/atl-linux-arm64 beside that directory
#      (~/.local/bin/atl: ~/.local/lib/atl/atl-linux-arm64), where atl
#      looks for it unless $ATL_CONTAINER_BIN names another (left alone).
#
# Environment
#   ATL_VERSION      release tag to install (e.g. v0.1.7); default: latest
#   ATL_INSTALL_DIR  install directory; default: $HOME/.local/bin
#
# Requirements: Linux (amd64 or arm64) or macOS on Apple Silicon, curl,
# sha256sum or shasum, openssl >= 3 (macOS's own openssl is LibreSSL:
# Homebrew's openssl@3 is found where brew installs it).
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

openssl3() { # openssl binary: is it OpenSSL >= 3?
	case "$("$1" version 2>/dev/null || true)" in
		"OpenSSL "[3-9].* | "OpenSSL "[1-9][0-9].*) return 0 ;;
	esac
	return 1
}

sha256() { # file: its SHA-256, with whichever tool there is ($hasher)
	if [ "$hasher" = shasum ]; then
		shasum -a 256 "$1"
	else
		sha256sum "$1"
	fi
}

check_sum() { # binary: its checksum must be its SHA256SUMS line's, in text
	# ("<hash>  name") or binary ("<hash> *name") form; one line only
	want=$(sed -n "s/^\([0-9a-f]\{64\}\) [ *]$1\$/\1/p" SHA256SUMS)
	[ -n "$want" ] || err "$1 is not listed in SHA256SUMS; nothing installed"
	got=$(sha256 "$1") || err "cannot compute the checksum of $1; nothing installed"
	got=${got%% *}
	if [ "$got" != "$want" ]; then
		printf '%s: %s, SHA256SUMS: %s\n' "$1" "$got" "$want" >&2
		err "checksum verification FAILED for $1; nothing installed"
	fi
	say "  checksum:  $1: OK"
}

main() {
	case "$(uname -s)" in
		Linux) os=linux ;;
		Darwin) os=darwin ;;
		*) err "atl runs on Linux and macOS only (this is $(uname -s))" ;;
	esac
	case "$(uname -m)" in
		x86_64 | amd64) arch=amd64 ;;
		aarch64 | arm64) arch=arm64 ;;
		*) err "unsupported architecture: $(uname -m) (atl ships linux amd64 and arm64, darwin arm64)" ;;
	esac
	if [ "$os" = darwin ] && [ "$arch" != arm64 ]; then
		# A shell under Rosetta says x86_64 on an Apple Silicon Mac.
		[ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ] ||
			err "atl runs on macOS on Apple Silicon only (this Mac is $(uname -m))"
		arch=arm64
	fi

	need curl
	need install
	need mktemp
	if command -v sha256sum >/dev/null 2>&1; then
		hasher=sha256sum
	elif command -v shasum >/dev/null 2>&1; then
		hasher=shasum
	else
		err "sha256sum or shasum is required but neither was found on PATH (verification cannot be skipped)"
	fi
	openssl=
	if [ "$os" = darwin ]; then
		for o in openssl /opt/homebrew/opt/openssl@3/bin/openssl /usr/local/opt/openssl@3/bin/openssl; do
			if command -v "$o" >/dev/null 2>&1 && openssl3 "$o"; then
				openssl=$o
				break
			fi
		done
		ossl=$(openssl version 2>/dev/null || true)
		[ -n "$openssl" ] ||
			err "openssl >= 3 is required to verify the release signature (found: ${ossl:-none}; macOS's own is LibreSSL): brew install openssl@3"
	else
		need openssl
		ossl=$(openssl version 2>/dev/null || true)
		openssl3 openssl || err "openssl >= 3 is required to verify the release signature (found: ${ossl:-unknown})"
		openssl=openssl
	fi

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
	bin=atl-$os-$arch
	# The binaries to install, as the positional parameters: atl and, on
	# macOS, the companion, atl's static Linux build task containers run
	# (Docker Desktop's VM is the Mac's architecture).
	set -- "$bin"
	companion=
	if [ "$os" = darwin ]; then
		companion=atl-linux-$arch
		set -- "$@" "$companion"
	fi

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM
	cd "$tmp"

	say "atl install: release $tag, $os/$arch"
	for f in "$@" SHA256SUMS SHA256SUMS.sig; do
		fetch "$GH/releases/download/$tag/$f" "$f"
	done
	fetch "$RAW/$tag/internal/update/release-key.pub" release-key.pub

	# 1. signature over "atelier release <tag>\n" + SHA256SUMS (as in the README)
	{ printf 'atelier release %s\n' "$tag"; cat SHA256SUMS; } >signed
	if ! out=$("$openssl" pkeyutl -verify -pubin -inkey release-key.pub -rawin -in signed -sigfile SHA256SUMS.sig 2>&1); then
		printf '%s\n' "$out" >&2
		err "signature verification FAILED for SHA256SUMS of $tag; nothing installed"
	fi
	case "$out" in
		*"Signature Verified Successfully"*) say "  signature: $out" ;;
		*) printf '%s\n' "$out" >&2; err "unexpected openssl output; nothing installed" ;;
	esac

	# 2. checksums
	for f in "$@"; do
		check_sum "$f"
	done

	mkdir -p "$dir"
	# atl first, as atl update does: should the companion fail, the new atl
	# is there to install both again (atl update --force).
	install -m 0755 "$bin" "$dir/atl"
	say "atl install: installed $dir/atl"
	say "  $("$dir/atl" version 2>&1 || echo 'atl version failed')"
	if [ -n "$companion" ]; then
		# Beside the install dir as atl finds it: links resolved.
		phys=$(cd "$dir" && pwd -P)
		lib=${phys%/*}/lib/atl
		mkdir -p "$lib"
		install -m 0755 "$companion" "$lib/$companion"
		say "atl install: installed $lib/$companion (task containers run it)"
		if [ -n "${ATL_CONTAINER_BIN:-}" ]; then
			say "" "note: ATL_CONTAINER_BIN is set: task containers run $ATL_CONTAINER_BIN, not" \
				"  $lib/$companion; unset it to run the companion installed here"
		fi
	fi

	case ":$PATH:" in
		*":$dir:"*) ;;
		*) say "" "warning: $dir is not on your PATH. Add it, e.g.:" "  export PATH=\"$dir:\$PATH\"" ;;
	esac

	say "" "Next steps:" \
		"  atl workspace new work --repos ~/src/work   # where your git clones live" \
		"  cd ~/atelier/workspaces/work                 # select it (or: atl -w work ...)" \
		"  atl image build                              # task image: Claude Code, Antigravity, or both" \
		"  atl harness login claude                     # log the agent in (or: antigravity), once per workspace" \
		"  atl doctor                                   # checks everything, says what to fix" \
		"  atl                                          # the TUI" \
		"" "Requirements and details: $GH#install-on-the-host"
}

main "$@"
