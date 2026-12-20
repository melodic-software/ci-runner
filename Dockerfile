FROM ghcr.io/actions/actions-runner:2.339.1@sha256:c42d2486c3e48af611257202bf1616cceaa916d5b56d5a1c84a5a138d206e84f

ARG POWERSHELL_VERSION=7.6.10
ARG POWERSHELL_SHA256=e261cabc91c78a9afe8d1e5f24731ab0d38204735ab2ec94b0af55102652e10d
ARG GH_VERSION=2.108.0
ARG GH_SHA256=09e70fd99387e52be0194131aafbac111d3404970ccc0a936f77654bba5f691e
ARG NODE_VERSION=26.15.0
ARG NODE_SHA256=a531f5c08156828506cb0db029ef0ed4c4411482a2961763bcb1408ff2dbc0c0
ARG GO_VERSION=1.27.5
ARG GO_SHA256=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91
ARG UV_VERSION=0.14.0
ARG UV_SHA256=5ef099434875a9c9178db4c6d058b829f9b0619aaf9258ee38dec848acc216b9

USER root

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN apt-get update \
 && apt-get install --yes --no-install-recommends \
      bubblewrap \
      ca-certificates \
      clang \
      curl \
      git \
      git-lfs \
      jq \
      openssh-client \
      socat \
      sudo \
      unzip \
      zip \
      zlib1g-dev \
      zsh \
      zstd \
 && curl --fail --location --proto '=https' --tlsv1.2 \
      --output /tmp/powershell.tar.gz \
      "https://github.com/PowerShell/PowerShell/releases/download/v${POWERSHELL_VERSION}/powershell-${POWERSHELL_VERSION}-linux-x64.tar.gz" \
 && echo "${POWERSHELL_SHA256}  /tmp/powershell.tar.gz" | sha256sum --check --strict \
 && install --directory --owner=root --group=root --mode=0755 /opt/microsoft/powershell/7 \
 && tar --extract --gzip --file=/tmp/powershell.tar.gz --directory=/opt/microsoft/powershell/7 \
 && chmod 0755 /opt/microsoft/powershell/7/pwsh \
 && ln --symbolic /opt/microsoft/powershell/7/pwsh /usr/local/bin/pwsh \
 && curl --fail --location --proto '=https' --tlsv1.2 \
      --output /tmp/gh.tar.gz \
      "https://github.com/cli/cli/releases/download/v${GH_VERSION}/gh_${GH_VERSION}_linux_amd64.tar.gz" \
 && echo "${GH_SHA256}  /tmp/gh.tar.gz" | sha256sum --check --strict \
 && tar --extract --gzip --file=/tmp/gh.tar.gz --directory=/usr/local/bin \
      --strip-components=2 "gh_${GH_VERSION}_linux_amd64/bin/gh" \
 && chmod 0755 /usr/local/bin/gh \
 && curl --fail --location --proto '=https' --tlsv1.2 \
      --output /tmp/node.tar.gz \
      "https://nodejs.org/dist/v${NODE_VERSION}/node-v${NODE_VERSION}-linux-x64.tar.gz" \
 && echo "${NODE_SHA256}  /tmp/node.tar.gz" | sha256sum --check --strict \
 && install --directory --owner=root --group=root --mode=0755 /opt/nodejs \
 && tar --extract --gzip --file=/tmp/node.tar.gz --directory=/opt/nodejs --strip-components=1 \
 && ln --symbolic /opt/nodejs/bin/node /usr/local/bin/node \
 && ln --symbolic /opt/nodejs/bin/npm /usr/local/bin/npm \
 && ln --symbolic /opt/nodejs/bin/npx /usr/local/bin/npx \
 && curl --fail --location --proto '=https' --tlsv1.2 \
      --output /tmp/go.tar.gz \
      "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" \
 && echo "${GO_SHA256}  /tmp/go.tar.gz" | sha256sum --check --strict \
 && tar --extract --gzip --file=/tmp/go.tar.gz --directory=/usr/local \
 && ln --symbolic /usr/local/go/bin/go /usr/local/bin/go \
 && ln --symbolic /usr/local/go/bin/gofmt /usr/local/bin/gofmt \
 && curl --fail --location --proto '=https' --tlsv1.2 \
      --output /tmp/uv.tar.gz \
      "https://github.com/astral-sh/uv/releases/download/${UV_VERSION}/uv-x86_64-unknown-linux-gnu.tar.gz" \
 && echo "${UV_SHA256}  /tmp/uv.tar.gz" | sha256sum --check --strict \
 && tar --extract --gzip --file=/tmp/uv.tar.gz --directory=/usr/local/bin \
      --strip-components=1 "uv-x86_64-unknown-linux-gnu/uv" "uv-x86_64-unknown-linux-gnu/uvx" \
 && chmod 0755 /usr/local/bin/uv /usr/local/bin/uvx \
 && git lfs install --system \
 && install --directory --owner=runner --group=runner --mode=0755 \
      /home/runner/.dotnet \
      /home/runner/.dotnet/tools \
      /home/runner/.nuget \
      /home/runner/.nuget/packages \
 && rm --force /tmp/powershell.tar.gz /tmp/gh.tar.gz /tmp/node.tar.gz /tmp/go.tar.gz /tmp/uv.tar.gz \
 && rm --recursive --force /var/lib/apt/lists/*

COPY --chmod=0555 worker/set-state.sh /usr/local/libexec/ci-runner-set-state
COPY --chmod=0555 worker/job-started.sh /usr/local/libexec/ci-runner-job-started.sh
COPY --chmod=0555 worker/job-completed.sh /usr/local/libexec/ci-runner-job-completed.sh
COPY --chmod=0555 worker/capture-cgroup.sh /usr/local/libexec/ci-runner-capture-cgroup
COPY --chmod=0555 worker/entrypoint.sh /usr/local/bin/ci-runner-entrypoint

ENV DOTNET_INSTALL_DIR=/home/runner/.dotnet \
    DOTNET_ROOT=/home/runner/.dotnet \
    NUGET_PACKAGES=/home/runner/.nuget/packages \
    PATH=/home/runner/.dotnet:/home/runner/.dotnet/tools:${PATH} \
    ACTIONS_RUNNER_PRINT_LOG_TO_STDOUT=1 \
    ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/libexec/ci-runner-job-started.sh \
    ACTIONS_RUNNER_HOOK_JOB_COMPLETED=/usr/local/libexec/ci-runner-job-completed.sh \
    ImageOS=ubuntu24

LABEL org.opencontainers.image.source="https://github.com/melodic-software/ci-runner" \
      org.opencontainers.image.description="Ephemeral one-job GitHub Actions worker for ci-runner"

# Upstream actions-runner image defines the named `runner` user (UID/GID 1001 + `sudo` group) verified by `verify-worker-image.sh`: https://github.com/actions/runner/blob/main/images/Dockerfile
# hadolint ignore=DL3066
USER runner
WORKDIR /home/runner
ENTRYPOINT ["/usr/local/bin/ci-runner-entrypoint"]
CMD ["/home/runner/run.sh"]
