#!/usr/bin/env bash
set -Eeuo pipefail

: "${TEMP_CHECKSUM_FILE:?TEMP_CHECKSUM_FILE is required}"

find . -maxdepth 1 -type f ! -name SHA256SUMS -printf '%f\0' |
  LC_ALL=C sort --zero-terminated |
  xargs --null --no-run-if-empty sha256sum >"$TEMP_CHECKSUM_FILE"
[[ "$(wc -l <"$TEMP_CHECKSUM_FILE")" -eq 3 ]]
mv --force "$TEMP_CHECKSUM_FILE" SHA256SUMS
