#!/usr/bin/env bash
set -euo pipefail
shopt -s inherit_errexit

version_owner="https://raw.githubusercontent.com/melodic-software/ci-workflows/main/.github/actions/install-golangci-lint/action.yml"

fail() {
  printf 'scripts/install-golangci-lint.sh: %s\n' "$1" >&2
  exit 1
}

read_version_default() {
  awk '/^  [a-z0-9-]+:$/ { in_version = ($1 == "version:") }
    in_version && $1 == "default:" { print $2 }'
}

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
go_version="$(awk '/^go[[:space:]]+/{print $2; exit}' "$repo_root/go.mod")"
[[ -n "$go_version" ]] || fail "unable to read the Go version from $repo_root/go.mod"

action="$(curl --fail --silent --show-error --location --max-time 30 "$version_owner")" ||
  fail "cannot download $version_owner, which owns the golangci-lint version. Fix: if curl reports 404, point version_owner in this script at the file that now holds the version; otherwise run this again when the URL answers. Not a fix: writing a version into this script."

golangci_lint_version="$(read_version_default <<<"$action")"
[[ "$golangci_lint_version" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
  fail "$version_owner has no X.Y.Z default for its version input (read '$golangci_lint_version'). Fix: change read_version_default in this script to match how that file now names the version. Not a fix: writing a version into this script."

GOTOOLCHAIN="go${go_version}" GOFLAGS=-mod=mod go install \
  "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v${golangci_lint_version}"
