#!/usr/bin/env bash
# shellcheck shell=bash
set -euo pipefail

GOLANGCI_LINT_VERSION="2.15.0"

if [[ "${1:-}" == "--print-version" ]]; then
  printf '%s\n' "$GOLANGCI_LINT_VERSION"
  exit 0
fi

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd -- "$script_dir/.." && pwd)"
go_version="$(awk '/^go[[:space:]]+/{print $2; exit}' "$repo_root/go.mod")"

if [[ -z "$go_version" ]]; then
  echo "Unable to read Go version from $repo_root/go.mod" >&2
  exit 1
fi

GOTOOLCHAIN="go${go_version}" GOFLAGS=-mod=mod go install \
  "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v${GOLANGCI_LINT_VERSION}"
