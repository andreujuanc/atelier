#!/bin/sh
# Prints the content key of the base image: the SHA-256 of the Dockerfile's
# "base" stage (its lines from `FROM … AS base` up to the next FROM, without
# comments and blank lines), of the Dockerfile given (default: Dockerfile).
# The stage copies nothing from the build context, so nothing else goes
# into the image. release.yml tags each base image it builds key-<key> and
# reuses that image while the key stays the same, instead of publishing a
# new digest (a ~600 MB pull and a task image rebuild for every user) with
# every release. What the stage downloads (Debian packages, the newest
# Node.js of NODE_MAJOR) is not in the key: change the stage to refresh it.
set -eu
stage=$(awk '
	/^[Ff][Rr][Oo][Mm][[:space:]]/ {
		inbase = (NF >= 4 && tolower($(NF - 1)) == "as" && $NF == "base")
		if (!inbase && seen) exit
	}
	inbase { seen = 1 }
	inbase && !/^[[:space:]]*(#|$)/ { print }
' "${1:-Dockerfile}")
if [ -z "$stage" ]; then
	echo "base-key: no \"FROM … AS base\" stage in ${1:-Dockerfile}" >&2
	exit 1
fi
printf '%s\n' "$stage" | sha256sum | cut -c1-64
