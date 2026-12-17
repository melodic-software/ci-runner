#!/usr/bin/env bash
set -Eeuo pipefail

: "${CONTROLLER_SBOM:?CONTROLLER_SBOM is required}"
: "${RELEASE_VERSION:?RELEASE_VERSION is required}"
: "${SYFT_IMAGE:?SYFT_IMAGE is required}"

docker run --rm \
  --network none \
  --read-only \
  --cap-drop ALL \
  --security-opt no-new-privileges \
  --user 65534:65534 \
  --tmpfs /tmp:rw,noexec,nosuid,size=64m,mode=1777,uid=65534,gid=65534 \
  --env SYFT_CHECK_FOR_APP_UPDATE=false \
  --env SYFT_CACHE_DIR=/tmp/syft \
  --volume "$PWD/dist/stage:/scan:ro" \
  "$SYFT_IMAGE" \
  dir:/scan \
  --source-name ci-runner-windows-amd64 \
  --source-version "$RELEASE_VERSION" \
  --output spdx-json >"$CONTROLLER_SBOM"
jq --exit-status '.spdxVersion | startswith("SPDX-")' "$CONTROLLER_SBOM" >/dev/null
