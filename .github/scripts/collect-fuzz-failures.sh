#!/usr/bin/env bash
set -Eeuo pipefail

: "${FUZZ_FAILURES:?FUZZ_FAILURES is required}"

mkdir -p "$FUZZ_FAILURES"
git ls-files --others --exclude-standard -- \
  internal/control/testdata/fuzz/FuzzReadRequest \
  internal/runtime/docker/testdata/fuzz/FuzzReadSingleRegularArchive |
  while IFS= read -r file; do
    cp --parents "$file" "$FUZZ_FAILURES"
  done
