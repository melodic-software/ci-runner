#!/usr/bin/env bash
set -Eeuo pipefail
shopt -s inherit_errexit

: "${WORKER_DIGEST:?WORKER_DIGEST is required}"
: "${WORKER_CANDIDATE:?WORKER_CANDIDATE is required}"
: "${VERSION_REFERENCE:?VERSION_REFERENCE is required}"
: "${SOURCE_REFERENCE:?SOURCE_REFERENCE is required}"

[[ "$WORKER_DIGEST" =~ ^sha256:[0-9a-f]{64}$ ]]
docker buildx imagetools inspect "$WORKER_CANDIDATE" >/dev/null

inspect_digest() {
  local reference="$1"
  docker buildx imagetools inspect "$reference" --format '{{json .Manifest}}' |
    jq --exit-status --raw-output '.digest'
}

for reference in "$VERSION_REFERENCE" "$SOURCE_REFERENCE"; do
  temporary="$(mktemp)"
  set +e
  actual="$(inspect_digest "$reference" 2>"$temporary")"
  status=$?
  set -e
  if ((status == 0)); then
    rm -f -- "$temporary"
    if [[ "$actual" != "$WORKER_DIGEST" ]]; then
      echo "Existing tag $reference resolves to $actual, expected $WORKER_DIGEST" >&2
      exit 1
    fi
    continue
  fi
  if ! grep --extended-regexp --ignore-case --quiet 'not found|manifest unknown' "$temporary"; then
    cat "$temporary" >&2
    rm -f -- "$temporary"
    echo "Unable to prove whether $reference exists." >&2
    exit 1
  fi
  rm -f -- "$temporary"
  docker buildx imagetools create --tag "$reference" "$WORKER_CANDIDATE"
  actual="$(inspect_digest "$reference")"
  if [[ "$actual" != "$WORKER_DIGEST" ]]; then
    echo "Promoted tag $reference resolves to $actual, expected $WORKER_DIGEST" >&2
    exit 1
  fi
done
