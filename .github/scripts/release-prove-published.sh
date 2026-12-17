#!/usr/bin/env bash
set -Eeuo pipefail

: "${GH_TOKEN:?GH_TOKEN is required}"
: "${RELEASE_VERSION:?RELEASE_VERSION is required}"
: "${WORKER_DIGEST:?WORKER_DIGEST is required}"
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY is required}"
: "${GITHUB_REF:?GITHUB_REF is required}"
: "${GITHUB_SHA:?GITHUB_SHA is required}"

for attempt in {1..12}; do
  if gh release verify "$RELEASE_VERSION" --repo "$GITHUB_REPOSITORY"; then
    break
  fi
  if ((attempt == 12)); then
    echo 'Release is not provably immutable; OCI tags were not promoted.' >&2
    exit 1
  fi
  sleep 5
done
for asset in \
  "dist/ci-runner-${RELEASE_VERSION}-windows-amd64.zip" \
  "dist/ci-runner-${RELEASE_VERSION}-windows-amd64.spdx.json" \
  dist/compatibility.json dist/SHA256SUMS; do
  gh release verify-asset "$RELEASE_VERSION" "$asset" --repo "$GITHUB_REPOSITORY"
  gh attestation verify "$asset" \
    --repo "$GITHUB_REPOSITORY" \
    --signer-workflow "$GITHUB_REPOSITORY/.github/workflows/release-publish-image.yml" \
    --source-ref "$GITHUB_REF" \
    --source-digest "$GITHUB_SHA" \
    --deny-self-hosted-runners
done
gh attestation verify "oci://ghcr.io/$GITHUB_REPOSITORY@$WORKER_DIGEST" \
  --repo "$GITHUB_REPOSITORY" \
  --signer-workflow "$GITHUB_REPOSITORY/.github/workflows/release-publish-image.yml" \
  --source-ref "$GITHUB_REF" \
  --source-digest "$GITHUB_SHA" \
  --deny-self-hosted-runners
node .github/scripts/release-transaction.cjs verify-tag
