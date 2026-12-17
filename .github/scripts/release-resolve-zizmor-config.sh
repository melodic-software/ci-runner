#!/usr/bin/env bash
set -Eeuo pipefail

: "${STANDARDS_CHECKOUT:?STANDARDS_CHECKOUT is required}"
: "${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"

config=""
for candidate in .github/zizmor.yaml .github/zizmor.yml; do
  if [[ -f "$STANDARDS_CHECKOUT/$candidate" ]]; then
    config="$STANDARDS_CHECKOUT/$candidate"
    break
  fi
done
if [[ -z "$config" ]]; then
  echo "::error::standards checkout has no .github/zizmor.yaml or .github/zizmor.yml." >&2
  exit 1
fi
echo "file=$config" >>"$GITHUB_OUTPUT"
