"use strict";

const assert = require("node:assert/strict");
const { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } = require("node:fs");
const { tmpdir } = require("node:os");
const { delimiter, join, resolve } = require("node:path");
const { spawnSync } = require("node:child_process");
const test = require("node:test");

const script = resolve(__dirname, "release-prove-published.sh");

test("every published subject is checked against the full attestation policy", () => {
  const directory = mkdtempSync(join(tmpdir(), "release-prove-published-"));
  try {
    const calls = join(directory, "calls");
    const shims = [
      ["gh", 'printf "%s\\n" "$*" >>"$GH_CALLS"'],
      ["node", ":"],
    ];
    for (const [name, body] of shims) {
      writeFileSync(join(directory, name), `#!/usr/bin/env bash\n${body}\n`);
      chmodSync(join(directory, name), 0o755);
    }
    const sha = "a".repeat(40);
    const result = spawnSync("bash", [script], {
      cwd: directory,
      encoding: "utf8",
      env: {
        ...process.env,
        PATH: `${directory}${delimiter}${process.env.PATH}`,
        GH_CALLS: calls,
        GH_TOKEN: "test-token",
        RELEASE_VERSION: "v1.2.3",
        WORKER_DIGEST: "sha256:0",
        GITHUB_REPOSITORY: "octo/repo",
        GITHUB_REF: "refs/tags/v1.2.3",
        GITHUB_SHA: sha,
      },
    });
    assert.equal(result.status, 0, result.stderr);
    const policy = `--repo octo/repo --signer-workflow octo/repo/.github/workflows/release-publish-image.yml --source-ref refs/tags/v1.2.3 --source-digest ${sha} --deny-self-hosted-runners`;
    assert.deepEqual(
      readFileSync(calls, "utf8")
        .split("\n")
        .filter((call) => call.startsWith("attestation")),
      [
        "dist/ci-runner-v1.2.3-windows-amd64.zip",
        "dist/ci-runner-v1.2.3-windows-amd64.spdx.json",
        "dist/compatibility.json",
        "dist/SHA256SUMS",
        "oci://ghcr.io/octo/repo@sha256:0",
      ].map((subject) => `attestation verify ${subject} ${policy}`),
    );
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
});
