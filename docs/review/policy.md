# Review policy

Repository-specific review policy for `melodic-software/ci-runner` (public Go GitHub Actions scale-set controller and hardened container worker image powering self-hosted fleet runners). Inherits the organization four-axis baseline and owner stop contract in [`standards/review/policy-defaults.md`](https://github.com/melodic-software/standards/blob/main/standards/review/policy-defaults.md).

## Risk

- **Container isolation and runtime security:** Changes touching `Dockerfile`, `internal/seccomp/`, `internal/secret/`, `internal/childprocess/`, `internal/runtime/`, `worker/`, or privilege/cgroup boundaries directly protect host machines running CI jobs. Treat weakened seccomp profiles, secret leakage in logs/environment/state files, or broadened container capabilities as full-severity findings.
- **Supply-chain and release integrity:** Changes under `.github/workflows/release-publish-image.yml`, `.github/version-bump/policy.yaml`, `release/`, or `.github/scripts/release-*.sh` must preserve digest pinning, SBOM/checksum verification, ancestry checks, and rollback safety.
- **Public-repository cost and secret boundary:** Each job names the smallest runner role that fits it, with the public `ubuntu-24.04` fallback, or a public platform label such as `ubuntu-24.04-arm`. Ensure untrusted pull requests never access signing or registry credentials.

## Architecture

- **Clean Go package boundaries:** Keep `cmd/ci-runner-controller/` and `cmd/ci-runner/` thin entrypoints over cohesive `internal/` packages (`scaleset`, `controller`, `runtime`, `seccomp`, `secret`, `state`, `telemetry`, `config`, `control`, `host`).
- **Deterministic verification:** Preserve Go unit tests, fuzzing harnesses, `golangci-lint` complexity limits, and release-workflow contract tests (`.github/scripts/*.test.cjs`).

## Decisions

- Escalate changes to container isolation posture, runner scale-set registration or authentication protocols, supported host OS/architecture matrices, or release promotion and rollback contracts.
- Routine Go bug fixes, pinned dependency refreshes, test coverage improvements, and worker script fixes inside settled contracts proceed autonomously.

## Break-glass

- Red-`main` recovery reverts and urgent worker-security or fleet-unblocking hotfixes labeled `break-glass` may bypass non-security ceremony after Go tests, `golangci-lint`, and release contract tests pass.
- Break-glass never relaxes seccomp/secret isolation, digest pinning, or `docs/review/policy.md` self-edit review.
