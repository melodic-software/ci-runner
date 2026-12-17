#!/usr/bin/env bash
set -Eeuo pipefail

: "${RELEASE_VERSION:?RELEASE_VERSION is required}"
: "${GITHUB_SHA:?GITHUB_SHA is required}"

[[ "${GITHUB_REF_TYPE:-}" != tag ]] || [[ "$RELEASE_VERSION" =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*))?$ ]]
git merge-base --is-ancestor "$GITHUB_SHA" origin/main
commit_msg="$(git log -1 --format=%B "$GITHUB_SHA")"
if grep --extended-regexp --ignore-case --quiet '\[(skip ci|ci skip|no ci|skip actions|actions skip)\]|^[[:space:]]*skip-checks:[[:space:]]*true[[:space:]]*$' <<<"$commit_msg"; then
  echo 'Release commit message must not contain GitHub Actions skip-check directives.' >&2
  exit 1
fi
