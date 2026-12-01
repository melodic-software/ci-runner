# Immutable releases, digest-pinned images, and dependency freshness

Production installs consume a versioned Windows archive and an exact OCI digest
as one compatibility pair. Neither the release workflow nor provisioning uses a
mutable `latest` tag.

## Release output

A strict SemVer Git tag on a commit reachable from `main` runs the hosted
`Release` workflow. Before creating the tag, run
`gh workflow run release-publish-image.yml -R melodic-software/ci-runner --ref main`
and wait for it to pass: a dispatch runs only the `Verify` job, so a freshness,
audit or test failure surfaces without reserving a tag. Tag the commit that run
verified, its `headSha` (`gh run view <run-id> --json headSha`), never a later
`main`. An active tag ruleset permits only organization owners to
create matching `v*` tags and blocks every other actor from creating, updating,
or deleting them. Build-metadata suffixes are rejected because OCI tag syntax
cannot preserve `+`. GitHub applies skip-check directives to tag-push events
before a workflow run exists. A commit selected for release must therefore not
contain `[skip ci]`, `[ci skip]`, `[no ci]`, `[skip actions]`, `[actions skip]`,
or a `skip-checks: true` trailer. Verify the exact target commit message before
creating its tag. If a protected tag is accidentally suppressed, the tag stays
reserved and immutable; publish the next patch version from a fresh reviewed
commit instead of moving or deleting the tag. `v0.1.6` is reserved by this rule
and has no release assets. The same one-way rule applies when the release
workflow itself fails on a tag: `v0.1.17` is reserved by a failed release
verification (workflow-audit findings on gate workflows added after `v0.1.16`)
and has no release assets; `v0.1.20` is reserved by a failed zizmor permissions
comment check on `actions-budget-monitor.yml` and has no release assets;
`v0.1.25` is reserved by a pedantic zizmor `anonymous-definition` finding on
the sync-managed `managed-files-guard.yml` and has no release assets;
`v0.1.28` is reserved by a failed official-source dependency freshness check
(hosted PowerShell 7.6.5 pinned past the 14-day window) and has no release
assets; `v0.1.29` is reserved by a failed release publication (`GITHUB_TOKEN`
draft creation was refused because `main` gained a workflow change after
tagging) and has no release assets; `v0.1.31` is reserved by a failed
official-source dependency freshness check (runner 2.338.0 flagged critical)
and has no release assets; `v0.1.32` is reserved by pedantic zizmor findings
(Dependabot cooldown below zizmor's default and an uncommented `actions: write`
permission) and has no release assets; `v0.1.34` is reserved by a failed
official-source dependency freshness check (Buildx 0.37.1, BuildKit 0.33.0,
Syft 1.52.0, and hosted gh 2.101.0 pinned past the 14-day window) and has no
release assets; `v0.1.35` is reserved by a pedantic zizmor
`undocumented-permissions` finding on the sync-managed
`pr-check-managed-files-hosted.yml` and has no release assets; `v0.1.37` is
reserved by a failed official-source dependency freshness check
([run 42503798934](https://github.com/melodic-software/ci-runner/actions/runs/42503798934):
Buildx 0.38.0, BuildKit 0.34.0, zizmor 1.30.1, govulncheck 1.8.0, hosted
PowerShell 7.6.6 and gh 2.102.0, Node.js 24.21.0, and the `ci-workflows` pin
past the 14-day window) and has no release assets; `v0.1.39` is reserved by a
failed official-source dependency freshness check
([run 46696328185](https://github.com/melodic-software/ci-runner/actions/runs/46696328185):
Buildx 0.38.2, BuildKit 0.34.2, syft 1.57.0, hosted PowerShell 7.6.9 and gh
2.103.3, and Node.js 26.13.0 past the 14-day window) and has no release assets;
`v0.1.40` is reserved by a pedantic zizmor `undocumented-permissions` finding
on four sync-managed workflows
([run 46698728027](https://github.com/melodic-software/ci-runner/actions/runs/46698728027))
and has no release assets.

Pull-request and branch CI delegates native Linux and Windows analysis, Linux
race and module checks, Windows ordinary tests, and vulnerability analysis to
the reusable Go-quality workflow, called at `main`. Its repository-local build
lane only cross-compiles the Windows executables, and active 30-second fuzzing
per target runs only on the weekly schedule or a manual dispatch. A release tag
still starts with a separate read-only job that reruns module verification, vet,
tests, race tests, vulnerability scanning, workflow-script tests, Actionlint with
ShellCheck, Zizmor, Windows compilation, official-source dependency freshness,
and a local worker-image contract build against that exact tag. Only the
dependent publication job receives the combined job-scoped `contents:write`,
`packages:write`, `attestations:write`, `artifact-metadata:write`, and
`id-token:write` grant; the final image-promotion job retains only
`contents:read` and `packages:write`. It produces:

- `ci-runner-vX.Y.Z-windows-amd64.zip`, containing the interactive CLI, the
  windowless Task Scheduler controller, and the compatibility schema;
- an SPDX JSON SBOM for the Windows executables;
- `compatibility.json` with source SHA, archive digest, exact worker digest,
  runner/Scale Set Client/Go/PowerShell versions, the checksum-verified Buildx
  asset, exact BuildKit and SBOM-generator index/platform digests, and evidence
  references;
- `SHA256SUMS`;
- a Linux x64 worker image identified by its exact digest, with version and
  source-SHA tags promoted under the workflow's write-once contract;
- GitHub build-provenance attestations for every checksummed file and the OCI
  image; and BuildKit SBOM/provenance attestations attached to the image.

Worker build provenance explicitly sets `create-storage-record:true` while
pushing the attestation to the untagged OCI digest. Before uploading release
evidence or publishing the GitHub release, the workflow requires the action's
`storage-record-ids` output to contain at least one numeric GitHub storage-record
ID. An absent or malformed output fails the publication job, so the separate tag
promotion job cannot run. `artifact-metadata:write` exists only on the
publication job that performs this check.

The image base, third-party GitHub Actions, analyzers, and publication actions are
immutable pins. First-party (`melodic-software/*`) and official-vendor (`actions/*`,
`github/*`, `anthropics/*` and the other vendor owners) Actions run unpinned: at
`@main` or a moving major tag. Same-line release comments allow Dependabot to
recognize SHA-pinned third-party Actions. The workflow `uses:` lines and the
Dockerfile `FROM` line are the only record of those pins, so a Dependabot bump
needs no other edit: `scripts/ReleasePinSources.ps1` reads them, and
`Test-ReleasePins.ps1` requires every third-party Action to carry a `# vX.Y.Z`
comment and name one release per repository. `release/dependencies.json` keeps
only what those lines cannot carry: archive checksums, image digests of release
tooling, and sources. The release workflow's freshness gate validates each pinned
Action's current tag and tag-to-commit mapping, the runner tag's GHCR digest, and
the runner archive digest against the SHA-256 the runner release notes publish.
One Dependabot group takes the auto-merge lane
(`pr-automerge-dependabot-hosted.yml`), which merges once `CI Status` passes:
`vendor-actions` carries minor and patch bumps of `actions/*`, `github/*` and
`anthropics/*` Actions. Every other update PR is review-only.

On a first run, the workflow pushes the BuildKit result without a tag, pulls and
contract-tests that exact registry digest, publishes and verifies the immutable
GitHub release, and only then promotes the same image index to both verified
version/source tags. Publication explicitly creates a source-marked draft, reconciles its
exact four assets by digest, and publishes it only after re-peeling the remote
tag to the event source SHA. A cancelled run can resume that exact owned draft;
ambiguous or foreign same-tag drafts fail closed. The draft and publish requests
omit `target_commitish`: GitHub ignores it when the tag already exists, and a
target commit that differs from the default branch under `.github/workflows/`
makes GitHub refuse the request for a `GITHUB_TOKEN`. Lost responses after draft
creation, asset upload, and publication are covered by injected-failure tests.
A rerun accepts an existing published destination only after proving the release
is immutable, its asset set and checksums are exact, every asset and the worker
digest has the expected hosted-build attestation, the compatibility manifest
matches the reviewed dependency pins, and any existing OCI tag already resolves
to the proven digest. An absent destination may be created; an ambiguous lookup
or conflicting destination fails closed. All release workflows share one
non-cancelling maximal concurrency queue so this workflow's release requests
cannot race promotion. GHCR does not provide registry-enforced immutable tags:
another actor with package write access could still retarget either tag. The
workflow therefore treats each tag as write-once, rejects a conflicting
destination, verifies it after promotion, and deploys only by the exact digest.
Package write access must remain limited to the publication job. GitHub retains
at most 100 pending runs for `queue: max`; an
additional request is cancelled by the platform and must be deliberately
re-dispatched.

Provisioning first verifies the ZIP checksum from `SHA256SUMS`, then independently
runs `gh attestation verify --repo melodic-software/ci-runner` for the ZIP,
external `compatibility.json`, and `SHA256SUMS`. The release workflow attests all
three as separate subjects (and also attests the SBOM), so replacing the external
manifest and checksums cannot substitute a worker digest. Only after those checks
does provisioning read `compatibility.json` and change the `current` junction.
Rollback selects one of the retained prior manifests and digests; it never retags
an older image.

Signed release tags are optional future hardening, not a publication dependency.
The implemented trust chain is the protected source ref and exact source SHA,
GitHub-hosted OIDC build provenance, independently attested release subjects,
checksums, and the exact GHCR digest. Version/source tags are discoverability
aliases verified by the workflow, not deployment identities.

Authoritative references:

- [GitHub artifact attestations](https://docs.github.com/en/actions/how-tos/secure-your-work/use-artifact-attestations)
- [GitHub immutable releases](https://docs.github.com/en/code-security/how-tos/secure-your-supply-chain/establish-provenance-and-integrity/prevent-release-changes)
- [GitHub release integrity verification](https://docs.github.com/en/code-security/how-tos/secure-your-supply-chain/secure-your-dependencies/verify-release-integrity)
- [GitHub REST release and asset lifecycle](https://docs.github.com/en/rest/releases/releases)
- [GitHub CLI release creation and draft immutability boundary](https://cli.github.com/manual/gh_release_create)
- [GitHub workflow concurrency](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency)
- [GitHub Container registry digest pulls](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry#pull-by-digest)
- [GitHub Packages permissions](https://docs.github.com/en/packages/learn-github-packages/about-permissions-for-github-packages)
- [GitHub immutable action guidance](https://docs.github.com/en/actions/reference/security/secure-use#using-third-party-actions)
- [Docker build attestations](https://docs.docker.com/build/metadata/attestations/)
- [Docker SBOM attestations](https://docs.docker.com/build/metadata/attestations/sbom/)
- [Anchore Syft releases](https://github.com/anchore/syft/releases)
- [Anchore Syft container](https://github.com/anchore/syft/pkgs/container/syft)
- [NIST Secure Software Development Framework](https://csrc.nist.gov/pubs/sp/800/218/final)

## Freshness policy

The release workflow's freshness gate runs on every publication against
official release APIs, the Node.js LTS index, GHCR manifest, Go module proxy, analyzer release feeds, and GitHub's Ubuntu
24.04 hosted-image manifest. PowerShell tracks the hosted manifest rather than
getting ahead of it, preserving cloud parity. SBOM generation executes Anchore's
exact Syft image digest with no network, a read-only filesystem, no capabilities,
and a read-only artifact mount, so publication never downloads a mutable
installer or `latest`:

- adopt a GitHub runner release only once it is 3 days old, or 7 days for a new
  major version; a critical/CVE release is exempt;
- create or refresh update evidence within 24 hours of detection;
- target validation and promotion within seven days;
- fail after 14 days of unresolved drift;
- fail immediately when runner release notes identify a critical/CVE release or
  when the digest behind the pinned runner tag changes;
- retain at least the latest three known-good compatibility pairs;
- never auto-merge controller, runner, image, toolchain, Scale Set Client,
  Action, or release changes, except the `vendor-actions` lane's minor and patch
  Action bumps.

A partial drain may advance mechanical toolchain and publication pins while
holding a third-party Action pin such as `docker/build-push-action`. Record the
reviewed hold in `release/dependency-drift-review.json` under the gate's row
name (`github-action:docker/build-push-action`); the release freshness gate
continues to report the held row until one pull request moves every reference
together.

Between releases, `.github/workflows/maintenance-check-dependency-freshness.yml`
runs the same check daily at 06:41 UTC, or on a manual dispatch, so drift is
fixed before a tag is pushed. Drift does not fail that run. It keeps one issue,
titled `Dependency freshness: drift at or past the promotion target` and
labeled `dependencies`, open while any row hard-fails or is at
least seven days old, the promotion target above. Each run rewrites its body
with the full drift table, reviewed holds marked, and the run link, and closes
it once no such row remains. A run that cannot complete the check fails and
leaves the issue as it was.

The runner cooldown is the `-RunnerCooldownDays` and `-RunnerMajorCooldownDays`
defaults of `scripts/Test-DependencyFreshness.ps1`, beside `-HardFailAfterDays`.
The gate reports a runner release younger than its cooldown under
`cooldownHeld`, not as drift, so its `latest` for the runner is the newest
release a bump may adopt. A held release is not drift, so it cannot hard-fail
on age; once eligible, it ages from its publication date, leaving 11 days (7
for a major) to adopt it before the hard fail. Counting from publication keeps the
30-day reconciliation below unchanged. Dependabot's Docker lane, which rewrites
the Dockerfile `FROM` line, holds every runner tag for its flat 7-day
`default-days`; Docker takes no SemVer cooldown keys
([Dependabot cooldown](https://docs.github.com/en/code-security/reference/supply-chain-security/dependabot-options-reference#cooldown-)).

GitHub progressively deploys runner versions. A release PR therefore must also
confirm the version offered in the organization runner setup UI/API before
promotion. A passing drift check is necessary but is not promotion approval.

This policy is deliberately stricter than GitHub's platform enforcement for
update-disabled runners, which stops queuing jobs to a runner more than 30 days
behind the latest release and pauses queuing immediately when a critical
security update is published. The 14-day hard-fail satisfies the 30-day rule
with margin. The critical/CVE clause has no grace period the drift check could
beat: outside a release the check runs daily or on manual dispatch, and it neither
rebuilds nor stops deployed workers, so the required
control for a critical release is the expedited rebuild fast-path in the
provisioning rolling-upgrade runbook, with GitHub's platform-side queuing
pause as the enforcement backstop. This reconciliation is a maintained
invariant, not a coincidence — relaxing the 14-day window, the critical
detection, or the fast-path requires re-verifying it. See the
[self-hosted runner reference](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)
and the
[minimum-version enforcement timeline](https://github.blog/changelog/2026-06-12-github-actions-minimum-version-enforcement-timeline-for-self-hosted-runners/).

Optional OTLP export is disabled by default and follows the same release,
compatibility, and rollback policy as the controller. Enabling telemetry does
not change worker admission, draining, artifact durability, or promotion
approval requirements.
