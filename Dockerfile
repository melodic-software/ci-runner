FROM ghcr.io/actions/actions-runner:2.338.2@sha256:6d0b2d80d80f143f77dcb676e50920100bbb547e39e883454d57f45ab8c31300

ARG POWERSHELL_VERSION=7.6.10
ARG POWERSHELL_SHA256=e261cabc91c78a9afe8d1e5f24731ab0d38204735ab2ec94b0af55102652e10d
ARG GH_VERSION=2.105.0
ARG GH_SHA256=79e7ab5db738c48777b696e374f8b428f0647debfb424f44d2f426370407fe2f
ARG NODE_VERSION=26.14.0
ARG NODE_SHA256=a7fa9204c3f21869de0e3e6658ad8fbd119ade99de373d5791c3b72a7f34341c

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
 && git lfs install --system \
 && install --directory --owner=runner --group=runner --mode=0755 \
      /home/runner/.dotnet \
      /home/runner/.dotnet/tools \
      /home/runner/.nuget \
      /home/runner/.nuget/packages \
 && rm --force /tmp/powershell.tar.gz /tmp/gh.tar.gz /tmp/node.tar.gz \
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

USER runner
WORKDIR /home/runner
ENTRYPOINT ["/usr/local/bin/ci-runner-entrypoint"]
CMD ["/home/runner/run.sh"]
