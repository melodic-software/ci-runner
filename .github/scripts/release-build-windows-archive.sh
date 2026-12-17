#!/usr/bin/env bash
set -Eeuo pipefail

: "${RELEASE_VERSION:?RELEASE_VERSION is required}"

mkdir -p dist/stage
version="${RELEASE_VERSION#v}"
version_symbol='github.com/melodic-software/ci-runner/internal/buildinfo.Version'
go build -trimpath -buildvcs=true \
  -ldflags="-s -w -X ${version_symbol}=${version}" \
  -o dist/stage/ci-runner.exe ./cmd/ci-runner
go build -trimpath -buildvcs=true \
  -ldflags="-s -w -H=windowsgui -X ${version_symbol}=${version}" \
  -o dist/stage/ci-runner-controller.exe ./cmd/ci-runner-controller
cp release/compatibility.schema.json dist/stage/
(
  cd dist/stage
  for file in ci-runner.exe ci-runner-controller.exe compatibility.schema.json; do
    sha256sum "$file"
  done >CONTENTS.sha256
  [[ "$(wc -l <CONTENTS.sha256)" -eq 3 ]]
  grep --extended-regexp --count '^[0-9a-f]{64}  [A-Za-z0-9._-]+$' CONTENTS.sha256 | grep --fixed-strings --line-regexp 3
  zip -X -9 "../ci-runner-${RELEASE_VERSION}-windows-amd64.zip" \
    ci-runner.exe ci-runner-controller.exe compatibility.schema.json CONTENTS.sha256
)
mapfile -t members < <(zipinfo -1 "dist/ci-runner-${RELEASE_VERSION}-windows-amd64.zip")
[[ "${members[*]}" == 'ci-runner.exe ci-runner-controller.exe compatibility.schema.json CONTENTS.sha256' ]]
