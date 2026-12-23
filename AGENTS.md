# ci-runner

Public Go GitHub Actions scale-set controller (`cmd/ci-runner-controller`), operator CLI (`cmd/ci-runner`), and hardened Linux container worker image (`Dockerfile`, `worker/`).

## Operational safety: live Windows state files

- **Never open live Windows controller state files directly over WSL `/mnt/c` (9p) mounts** — including `state/jobs.json`, `state/desired.json`, `state/observed.json`, `state/restart-completed.json`, and `state/runner-assign-times.json`.
- Holding an open file handle across 9p can cause Windows `MoveFileExW` atomic replacement (`internal/state/fs/replace_windows.go`) to hit `ERROR_SHARING_VIOLATION` or `ERROR_ACCESS_DENIED`, even with bounded transient retry.
- Inspect live state with the CLI instead:
  - `ci-runner host status --json`
  - `ci-runner host doctor --json`
  - `ci-runner host logs --audit --json`
- If raw JSON inspection is required, copy the file to a separate scratch location first and read the copy.

## Worktrees and pull requests

- Edit inside a dedicated linked worktree created off `origin/HEAD`, never the main checkout:

  ```bash
  git fetch origin
  git worktree add -b <type>/<slug> <worktree-path> origin/HEAD
  ```

- Pass `-R melodic-software/ci-runner` on `gh` commands when running outside this repository.
- Public repository: never commit secrets, tokens, hostnames, or machine-specific paths.
- Follow `docs/review/policy.md` for container isolation (`Dockerfile`, `internal/seccomp/`, `internal/secret/`, `internal/runtime/`, `worker/`) and release-integrity changes.

## Verification commands

- Go tests (all packages): `go test -race -count=1 -timeout=10m ./...`
- Targeted state/job-index tests: `go test -race -count=1 ./internal/state/fs/... ./internal/jobindex/...`
- Windows cross-compile (CI parity):
  - `CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -o /dev/null ./cmd/ci-runner`
  - `CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags=-H=windowsgui -o /dev/null ./cmd/ci-runner-controller`
- Go lint and formatting: `golangci-lint run --config .golangci.yml ./...` and `gofmt -l .`
- Workflow and release contract tests: `node --test .github/scripts/*.test.cjs`
