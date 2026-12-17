#!/usr/bin/env bash
set -Eeuo pipefail

: "${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"

if [[ "${EXISTING:-}" == 'true' ]]; then
  digest="${EXISTING_DIGEST:-}"
else
  digest="${NEW_DIGEST:-}"
fi
[[ "$digest" =~ ^sha256:[0-9a-f]{64}$ ]]
echo "worker_digest=$digest" >>"$GITHUB_OUTPUT"
