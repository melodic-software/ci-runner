#!/usr/bin/env bash
set -Eeuo pipefail

: "${WORKER_CANDIDATE:?WORKER_CANDIDATE is required}"
: "${SCANNER_MANIFEST_DIGEST:?SCANNER_MANIFEST_DIGEST is required}"
: "${RUNNER_TEMP:?RUNNER_TEMP is required}"

docker pull "$WORKER_CANDIDATE"
./scripts/verify-worker-image.sh "$WORKER_CANDIDATE"
docker buildx imagetools inspect "$WORKER_CANDIDATE" --format '{{json .SBOM}}' >"$RUNNER_TEMP/worker-sbom.json"
docker buildx imagetools inspect "$WORKER_CANDIDATE" --format '{{json .Provenance}}' >"$RUNNER_TEMP/worker-provenance.json"
jq --exit-status '
  (if has("SPDX") then .SPDX else .["linux/amd64"].SPDX end)
  | .SPDXID == "SPDXRef-DOCUMENT" and (.packages | type == "array")
' "$RUNNER_TEMP/worker-sbom.json" >/dev/null
jq --exit-status --arg digest "${SCANNER_MANIFEST_DIGEST#sha256:}" '
  (if has("SLSA") then .SLSA else .["linux/amd64"].SLSA end)
  | (.buildDefinition.resolvedDependencies | type == "array")
    and .buildDefinition.buildType == "https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md"
    and any(.buildDefinition.resolvedDependencies[]?; .digest.sha256 == $digest)
' "$RUNNER_TEMP/worker-provenance.json" >/dev/null
