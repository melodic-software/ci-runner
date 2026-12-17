#!/usr/bin/env bash
set -Eeuo pipefail

: "${GITHUB_OUTPUT:?GITHUB_OUTPUT is required}"
: "${EVENT_NAME:?EVENT_NAME is required}"
: "${REPO:?REPO is required}"
: "${REPO_ID:?REPO_ID is required}"

emit_stop() {
  {
    echo 'proceed=false'
    echo 'pr-number='
    echo 'head-sha='
    echo 'options-json={}'
  } >>"$GITHUB_OUTPUT"
}

emit_proceed() {
  local pr_number="$1" head_sha="$2" stage="$3" options_json
  options_json="$(jq -nc --arg stage "$stage" '{"stage":$stage,"role":"reviews","config-path":"automation.json"}')"
  {
    echo 'proceed=true'
    printf 'pr-number=%s\n' "$pr_number"
    printf 'head-sha=%s\n' "$head_sha"
    printf 'options-json=%s\n' "$options_json"
  } >>"$GITHUB_OUTPUT"
}

if [[ "$EVENT_NAME" == 'workflow_dispatch' ]]; then
  if [[ "${GITHUB_REF:-}" != 'refs/heads/main' || "${VERIFY_PROCEED:-}" != 'true' ]]; then
    emit_stop
    exit 0
  fi
  if [[ ! "${PR_NUMBER:-}" =~ ^[1-9][0-9]*$ ]]; then
    echo "::error::pr-number must be a positive integer."
    exit 1
  fi
  pr_meta="$(gh api "repos/$REPO/pulls/$PR_NUMBER" --jq '[.head.sha, (.head.repo.full_name // ""), ((.head.repo.id // "") | tostring)] | join("\n")')"
  mapfile -t meta <<<"$pr_meta"
  resolved_sha="${meta[0]:-}"
  head_repo="${meta[1]:-}"
  head_repo_id="${meta[2]:-}"
  if [[ "$head_repo" != "$REPO" || "$head_repo_id" != "$REPO_ID" ]]; then
    echo "::error::PR #$PR_NUMBER does not originate from $REPO."
    exit 1
  fi
  if [[ ! "$resolved_sha" =~ ^[0-9a-f]{40}$ ]]; then
    echo "::error::Resolved head SHA for PR #$PR_NUMBER is invalid."
    exit 1
  fi
  if [[ -n "${INPUT_HEAD_SHA:-}" && "$INPUT_HEAD_SHA" != "$resolved_sha" ]]; then
    echo "::error::Supplied head-sha does not match PR #$PR_NUMBER head ($resolved_sha)."
    exit 1
  fi
  emit_proceed "$PR_NUMBER" "$resolved_sha" "${INPUT_STAGE:-all}"
  exit 0
fi

if [[ "$EVENT_NAME" != 'pull_request' || ! -f "${GITHUB_EVENT_PATH:-}" ]]; then
  emit_stop
  exit 0
fi

release_bot_id='337859524'
dependabot_id='49699333'

pr_decision="$(
  jq -r \
    --arg repo "$REPO" \
    --arg repo_id "$REPO_ID" \
    --arg release_bot_id "$release_bot_id" \
    --arg dependabot_id "$dependabot_id" \
    '
    (.pull_request // null) as $pr
    | if $pr == null then "false"
      elif ($pr.head.repo.full_name // "") != $repo then "false"
      elif (($pr.head.repo.id // "") | tostring) != $repo_id then "false"
      elif ($pr.draft // false) then "false"
      elif (.action == "unlabeled" and (.label.name // "") != "do-not-merge") then "false"
      elif (($pr.labels // []) | map(.name) | index("do-not-merge")) != null then "false"
      elif (
        ((.sender.id // "") | tostring) == $release_bot_id
        and ($pr.user.login // "") == "melodic-release[bot]"
        and (($pr.user.id // "") | tostring) == $release_bot_id
        and (($pr.head.ref // "") | startswith("release/"))
      ) then "false"
      elif ((.sender.id // "") | tostring) == $dependabot_id then "false"
      else ["true", ($pr.number | tostring), ($pr.head.sha // "")] | join("\n")
      end
    ' "$GITHUB_EVENT_PATH"
)"

mapfile -t decision <<<"$pr_decision"
if [[ "${decision[0]:-false}" != 'true' ]]; then
  emit_stop
  exit 0
fi

pr_number="${decision[1]:-}"
head_sha="${decision[2]:-}"
if [[ ! "$pr_number" =~ ^[1-9][0-9]*$ || ! "$head_sha" =~ ^[0-9a-f]{40}$ ]]; then
  emit_stop
  exit 0
fi

emit_proceed "$pr_number" "$head_sha" 'all'
