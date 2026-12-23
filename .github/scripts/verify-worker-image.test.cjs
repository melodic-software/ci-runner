"use strict";

const assert = require("node:assert/strict");
const { chmodSync, mkdtempSync, readFileSync, rmSync, writeFileSync } = require("node:fs");
const { tmpdir } = require("node:os");
const { delimiter, join, resolve } = require("node:path");
const { spawnSync } = require("node:child_process");
const test = require("node:test");

const repoRoot = resolve(__dirname, "..", "..");
const script = join(repoRoot, "scripts", "verify-worker-image.sh");
const dockerfile = readFileSync(join(repoRoot, "Dockerfile"), "utf8");

function verify(source) {
  const directory = mkdtempSync(join(tmpdir(), "verify-worker-image-"));
  try {
    const path = join(directory, "Dockerfile");
    writeFileSync(path, source);
    const docker = join(directory, "docker");
    writeFileSync(docker, "#!/usr/bin/env bash\necho reached >&2\nexit 42\n");
    chmodSync(docker, 0o755);
    const result = spawnSync("bash", [script, "example", path], {
      encoding: "utf8",
      env: {
        ...process.env,
        PATH: `${directory}${delimiter}${process.env.PATH}`,
      },
    });
    return [result.status, result.stderr.replace(path, "Dockerfile")];
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

const withoutArg = (name) => dockerfile.replace(new RegExp(`^ARG ${name}=.*$`, "mu"), "");
const rejection = (name) => [1, `Dockerfile must have exactly one pinned ${name} ARG line\n`];

test("the reviewed Dockerfile pins pass before the image is inspected", () => {
  assert.deepEqual(verify(dockerfile), [42, "reached\n"]);
});

test("a missing or repeated tool version pin is rejected by name", () => {
  assert.deepEqual(verify(withoutArg("NODE_VERSION")), rejection("NODE_VERSION"));
  assert.deepEqual(verify(withoutArg("GO_VERSION")), rejection("GO_VERSION"));
  assert.deepEqual(verify(withoutArg("UV_VERSION")), rejection("UV_VERSION"));
  assert.deepEqual(verify(`${dockerfile}\nARG GO_VERSION=1.2.3\n`), rejection("GO_VERSION"));
});
