# Worker image contract

The worker is a disposable execution environment, not a credentialed control
plane. The Windows controller creates it only after GitHub returns a one-job JIT
configuration, streams that value over pre-start attached stdin, and starts
`/home/runner/run.sh`. The entrypoint exposes it to the official runner through
the documented `ACTIONS_RUNNER_INPUT_JITCONFIG` input, while keeping it out of
Docker's persistent container configuration and `docker inspect`. The container
is deleted after that job reaches a terminal state. No bootstrap or registration
script runs inside the worker.

## Reviewed upstream baseline

- Final base: `ghcr.io/actions/actions-runner:2.338.2@sha256:759a1d94a15b05941aba5196974ff43fe15b4cbba29b694b35cbc32a1166b232`.
- The tag is GitHub's runner release; the digest is the GHCR multi-platform index.
- The selected image is Ubuntu 24.04 and runs as the upstream `runner` identity
  (uid/gid 1001).
- The scale-set resource is created with `RunnerSetting.DisableUpdate=true`.
  GitHub requires an update-disabled runner to be refreshed within 30 days and
  may block it sooner for a critical release.
- PowerShell comes from Microsoft's checksummed `v7.6.10` Linux x64 release
  archive. That is the version in GitHub's Ubuntu 24.04 hosted-image manifest at
  reviewed commit `645299bb55e5a4d81c20ecb8758ee4c24e91d9d2`. The remaining
  compatibility packages come from Ubuntu 24.04.

The runner image pin is the Dockerfile `FROM` line; the other immutable
evidence and original source URLs are recorded in `release/dependencies.json`.
The release workflow's freshness gate independently resolves the official feeds
and blocks publication when a reviewed pin is stale.

Authoritative references:

- [GitHub self-hosted runner reference](https://docs.github.com/en/actions/reference/runners/self-hosted-runners)
- [Official runner image package](https://github.com/actions/actions-runner/pkgs/container/actions-runner)
- [Runner Scale Set Client Docker example](https://github.com/actions/scaleset/tree/v0.5.0/examples/dockerscaleset)
- [GitHub pre-job and post-job hooks](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/run-scripts)
- [GitHub runner releases](https://github.com/actions/runner/releases)
- [`setup-dotnet` v5.4.0 rootless installation guidance](https://github.com/actions/setup-dotnet/blob/26b0ec14cb23fa6904739307f278c14f94c95bf1/README.md#environment-variables)
- [`setup-dotnet` v5.4.0 install-directory implementation](https://github.com/actions/setup-dotnet/blob/26b0ec14cb23fa6904739307f278c14f94c95bf1/src/installer.ts#L329-L359)
- [.NET install-script environment contract](https://learn.microsoft.com/en-us/dotnet/core/tools/dotnet-install-script#set-environment-variables)
- [GitHub-hosted Ubuntu 24.04 software manifest](https://github.com/actions/runner-images/blob/645299bb55e5a4d81c20ecb8758ee4c24e91d9d2/images/ubuntu/Ubuntu2404-Readme.md)
- [PowerShell releases](https://github.com/PowerShell/PowerShell/releases)
- [Docker image pinning guidance](https://docs.docker.com/build/building/best-practices/#pin-base-image-versions)

## Image pull timeout

`workerImage.pullTimeout` bounds how long the controller waits for a worker
image pull — a first-run or updated-digest fetch of the multi-gigabyte runner
image — before failing the attempt. It is the operator knob for slow or metered
links; omit it to accept the checked-in default of 20 minutes.

## Installed compatibility surface

The derived layer contains only:

- CA certificates, curl, jq, zip/unzip, and OpenSSH client;
- Git and Git LFS;
- sudo, retaining the upstream passwordless-sudo behavior used by Actions
  runner containers;
- PowerShell;
- the GitHub CLI, pinned to the hosted-manifest version from its checksummed
  official release asset (Ubuntu's archive carries a years-stale `gh`);
- clang and zlib headers for native compilation;
- zstd, so `actions/cache` selects the same compression method as
  GitHub-hosted runners and cross-environment cache entries can match;
- bubblewrap (`bwrap`, not setuid) and socat, for the Claude review lanes'
  sandbox; `bwrap` can create namespaces only on a target whose
  `seccompProfile` is `userns`;
- zsh, for the dotfiles render lane's `zsh -n` syntax check of rendered zsh
  files.

.NET, Node.js, Python, and other versioned toolchains are deliberately absent.
Workflows install them with their official setup actions exactly as hosted jobs
do. The image provides writable installation locations, not a second, silently
drifting toolchain or toolcache.

Parity with the hosted Ubuntu 24.04 manifest is case-by-case, never wholesale:
a hosted-default tool joins this layer only when a governed lane empirically
needs it. zstd earned its place when the retired canary process's
hosted-to-self cache proof could not match versions against a gzip-only image; a medley lane's `pipx`
dependency was instead removed by invoking pip directly. The GitHub CLI earned
its place when the do-not-merge-gate exit-127 outage showed multiple governed
lanes (claude-review, link-check, queue-monitor-liveness, tool-version-drift,
medley's comment gates) shell out to `gh` on the fleet. bubblewrap and socat
are a fleet-only addition, not hosted parity: neither is in the hosted Ubuntu
24.04 manifest, so hosted runners still install them in-lane. They joined
because the melodic-software/ci-workflows review lanes (`pr-review.yml`,
`pr-review-security.yml`, `pr-review-cli.yml`) fail closed without `bwrap` and
skip apt only when both are on PATH; without them each of 34 fleet review jobs
spent 6 to 18 s in `apt-get update` and install and depended on
`archive.ubuntu.com` being reachable
([#532](https://github.com/melodic-software/ci-runner/issues/532)).
zsh joined for the same reason: the dotfiles `Test (render)` job installed it
with `apt-get` on every run, and one such install hung with no output until the
job's 30-minute timeout cancelled it.
Before migrating a hosted lane to the fleet, verify the lane's tool dependencies against this
image; a real gap is a reviewed Dockerfile addition and release, never an
in-lane workaround.

## Rootless .NET setup contract

The current official `actions/setup-dotnet` Linux default is
`/usr/share/dotnet`. Its own documentation warns that this default can be
unwritable on self-hosted Linux runners and directs operators to set
`DOTNET_INSTALL_DIR` to a user-writable path. The action passes that environment
variable to its bundled install script, adds the resolved directory to the job
`PATH`, and exports the same directory as `DOTNET_ROOT` after installation.

The image therefore establishes these paths before any workflow step runs:

- `DOTNET_INSTALL_DIR=/home/runner/.dotnet` makes every native-architecture
  `setup-dotnet` SDK/runtime installation rootless;
- `DOTNET_ROOT=/home/runner/.dotnet` gives apphosts and manually installed .NET
  the same runtime root even outside the setup action;
- `/home/runner/.dotnet` and `/home/runner/.dotnet/tools` lead `PATH`, covering
  both the SDK host and `dotnet tool install --global` output; and
- `NUGET_PACKAGES=/home/runner/.nuget/packages` makes restore/cache behavior
  explicit instead of relying on home-directory inference.

Those directories are created in the immutable layer as `runner:runner` with
mode `0755`. They live only in the disposable worker writable layer. A workflow
may still override these variables for a deliberate per-job layout, but the
default can never redirect an unprivileged install or restore to
`/usr/share/dotnet`.

The image intentionally does not set `RUNNER_TOOL_CACHE`,
`RUNNER_TOOLSDIRECTORY`, or `AGENT_TOOLSDIRECTORY`. The pinned official runner
[resolves its tool cache from the configured work directory and creates it when
the job starts](https://github.com/actions/runner/blob/7d737449ef346f6524f75688d0c9c95fa10ba10a/src/Runner.Worker/JobRunner.cs#L174-L176),
while [`setup-dotnet` installs through `DOTNET_INSTALL_DIR`](https://github.com/actions/setup-dotnet/blob/26b0ec14cb23fa6904739307f278c14f94c95bf1/src/installer.ts#L329-L359).
Keeping those runner variables dynamic avoids coupling the image to a work
folder chosen by the one-job JIT configuration; the non-root runner process owns
the disposable work tree it creates.

## Mandatory runtime invariants

The controller must create every worker with all of these properties:

- fresh container and writable layer for exactly one job;
- user `runner`, not root;
- no bind mounts or named volumes, including `_work`, home, temp, toolcache, or
  diagnostic paths;
- no Docker socket, host path, device, GPU, or privileged mode;
- Docker's built-in seccomp profile, or the embedded profile the target names
  in `seccompProfile`, passed inline and never read from a path;
- no GitHub App key, observer key, controller JWT, installation token, or other
  host credential in environment variables, arguments, labels, or files;
- no encoded JIT configuration in Docker config, inspection output, process
  arguments, controller state, or controller logs;
- CPU, memory, memory-plus-swap, and PID limits from validated host config;
- Docker `local` logging with the required, operator-configured
  `logs.docker.maxSize` / `logs.docker.maxFiles` (validation rejects a missing
  or non-positive value);
- runner stdout/stderr captured by the controller and `_diag` copied out before
  deletion through Docker's archive API, never through a host mount.

Container deletion is evidence-gated: the controller must durably index the
job/runner/container identity, drain stdout even after its configured output
cap, bound both raw `_diag` input and compressed output, publish both artifacts,
and finalize the catalog record first. Any persistence failure retains the
exited container for adoption and retry after controller restart. Retention
skips every open or freshly adopted record, removes the oldest finalized
records first, and writes a durable tombstone so deleted files are not
rediscovered as live evidence.

Jobs using service containers, job containers, Testcontainers, or a Docker
socket are outside this image's contract and stay GitHub-hosted.

The stock runner necessarily decodes the one-job JIT payload into its disposable
runner configuration files before connecting, and runner processes initially
receive that value as their documented input. Workflow code runs under the same
container identity and must therefore be treated as able to inspect its own
ephemeral, one-job runner credentials. This is not a host trust boundary. The
security boundary is that no reusable App key, observer credential, controller
JWT, installation token, Docker control socket, or host filesystem enters the
worker; the writable layer and its one-job credentials are destroyed after use.

Two residual risks are explicitly accepted rather than left implicit. First,
the CI engine is shared with non-CI host workloads: workers run on the same
Docker Desktop/WSL2 engine as the host's other containers. The measured
surfaces are closed (loopback-only dashboards on a separate bridge, no worker
Docker socket, digest pinning, per-worker resource caps); the irreducible
remainder is a shared-kernel escape — the same residual any container-based
runner carries. Revisit when (i) a higher-value workload lands on the same
engine, or (ii) concurrent cross-repo worker isolation becomes load-bearing;
the roadmap's isolated-VM backend is the escalation path. Second, concurrent
workers share the default bridge with inter-container communication enabled,
so sibling workers can reach each other — acceptable while all jobs are
single-tenant, first-party, and equally trusted; it is the finding that scales
with multi-repo tenancy, and the isolated-VM backend also resolves it.

For controller restart recovery, the image uses GitHub's documented
`ACTIONS_RUNNER_HOOK_JOB_STARTED` and `ACTIONS_RUNNER_HOOK_JOB_COMPLETED`
hooks. A root-owned entrypoint atomically initializes
`/home/runner/_runner_state/state` to `idle` immediately before starting the
runner; the hooks atomically replace it with `busy` and `completed`. The file is
inside the disposable writable layer and is copied through Docker's archive API;
it is never mounted from the host. Before recording `completed`, the terminal
hook snapshots cgroup-v2 `memory.peak`, `memory.swap.peak`, OOM events,
`cpu.stat` periods, throttling, and `usage_usec`, `pids.peak`, and aggregate
`io.stat` bytes into a compact, bounded, schema-versioned JSON file in the same
state directory. Schema version 2 adds `cpu.usageMicroseconds`; the controller
still accepts version 1 records from older images and treats their usage as
uncaptured, never as zero. Usage divided by job wall time is the CPUs the job
actually used. Near the `cpus` limit with a high throttled share, the job was
bound by its own quota, because the kernel counts only throttling "caused by
this cgroup's own bandwidth limit"
([cgroup v2 `cpu.stat`](https://docs.kernel.org/admin-guide/cgroup-v2.html#cpu-interface-files)).
Well below the limit with little throttling, it was waiting on something
else: other containers on the engine, I/O, or the network. These counters see
only the Linux VM. The Docker Desktop WSL2 kernel builds without
`CONFIG_PARAVIRT_TIME_ACCOUNTING` and reports zero steal time, so time Windows
withholds the VM's vCPUs is not subtracted from usage. Windows-side contention
can therefore still look like quota use; cross-check it against
`ci_runner.host.cpu.utilization`.
It publishes that file by same-directory atomic rename, then writes the identical
JSON as one reserved `ci-runner-resource-evidence-v1:` marker directly to
`/proc/1/fd/1`. The pinned runner redirects hook stdout and stderr through its
job-log pipeline instead of the worker process stdout that Docker captures.
Within this image, the non-root `run.sh` launcher remains PID 1 for the container
lifetime, shares uid 1001 with its hook descendants, and retains Docker's stdout
pipe. The hook therefore bypasses only the runner's output redirect, without a
mount, socket, host path, or elevated process. It queries that pipe's `PIPE_BUF`
and refuses an oversized marker so the single write cannot interleave with other
runner output. Only after the marker write attempt does it atomically set the
worker state to `completed`. It does not sample or resize the worker, and it
never removes or interrupts the container, consistent with GitHub's warning that
a post-job hook is not an autoscaler teardown mechanism.

Linux protects reopening another process's `/proc/<pid>/fd` entries through a
ptrace-style permission check, so this transport is an explicit pinned-image
contract rather than a general container assumption. The image verifier runs the
normal entrypoint as uid 1001, redirects a child hook's stdout and stderr as the
runner does, asserts the same-uid PID 1 descriptor is Docker's pipe, stops the
container, and requires the marker in `docker logs` but not in the redirected
hook output. A custom PID 1 supervisor was rejected: it would avoid the procfs
reopen but replace the upstream launcher's process lifecycle and require new,
security-sensitive guarantees for process-group `TERM`, `INT`, and `HUP`
forwarding, restart behavior, exact child waiting, and exit-code propagation.
The verified direct write is the smaller lifecycle change, and any failed reopen
still leaves the atomic sidecar available to the compatibility archive fallback.

The controller observes complete bounded lines while forwarding every Docker log
byte unchanged, strictly validates marker payloads through the same 32 KiB JSON
schema as the sidecar, and retains the last valid marker. It persists marker
evidence before independently attempting `_diag`; older images or log streams
without a valid marker retain the post-exit Docker archive fallback. A missing
Docker archive endpoint, absent cgroup field, or invalid payload creates a
bounded controller-owned fallback record; it does not infer a zero peak or a job
failure. Failure to durably persist either the fallback or real evidence retains
the exited container for the same evidence retry contract as logs and `_diag`.
The sidecar path is derived from the existing diagnostic archive so
schema-version-1 `jobs.json` remains readable by v0.1.9 after rollback. Workflow
code shares the disposable runner identity and can alter both its writable layer
and stdout, so even a schema-valid marker is capacity-tuning telemetry with the
same trust as the sidecar, not a security attestation.

`scripts/verify-worker-image.sh` verifies the immutable image metadata, approved
tool surface, exact runner version, non-root identity, rootless .NET/NuGet
environment and directory ownership, absence of runner toolcache overrides,
absence of baked JIT or credential variables, required stdin handoff,
passwordless sudo, a `bwrap` without the setuid bit, the exact
`idle → busy → completed` hook sequence, and that versioned language toolchains installed by this derived layer (`dotnet`,
`node`, `npm`, `npx`) are absent from PATH so workflows must install them
with their official setup actions. The runner's internal `externals/node*`
runtimes are not a workflow `node` on PATH. Ubuntu 24.04's `python3` OS
package may exist on the official actions-runner base; that is not a
versioned Actions toolchain and is not a substitute for `actions/setup-python`.
Runtime isolation is verified in the controller adapter tests and observed
live during each release's first rolling-host rollout because it is a
container-create contract rather than an image property.

`completed` means workflow steps have finished; GitHub runs the completed hook
before its final job protocol finishes. The controller must still wait for
container exit or the authoritative Scale Set Client completion signal. It may
never use `completed` alone as permission to terminate a running container.
