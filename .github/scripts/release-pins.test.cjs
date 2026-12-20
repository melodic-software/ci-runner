"use strict";

const assert = require("node:assert/strict");
const {
  cpSync,
  mkdtempSync,
  readFileSync,
  readdirSync,
  rmSync,
  writeFileSync,
} = require("node:fs");
const { tmpdir } = require("node:os");
const { join, resolve } = require("node:path");
const { spawnSync } = require("node:child_process");
const test = require("node:test");

const repositoryRoot = resolve(__dirname, "..", "..");
const workflowDirectory = join(repositoryRoot, ".github", "workflows");

const pinnedAction = readdirSync(workflowDirectory)
  .filter((name) => name.endsWith(".yml"))
  .map(
    (name) =>
      /docker\/build-push-action@[0-9a-f]{40} # v[0-9]+\.[0-9]+\.[0-9]+/u.exec(
        readFileSync(join(workflowDirectory, name), "utf8"),
      )?.[0],
  )
  .find((reference) => reference !== undefined);
const bumpedAction = `docker/build-push-action@${"a".repeat(40)} # v999.0.0`;
const runnerFrom = /^FROM ghcr\.io\/actions\/actions-runner:\S+$/mu.exec(
  readFileSync(join(repositoryRoot, "Dockerfile"), "utf8"),
)?.[0];

function checkPins(edit) {
  const root = mkdtempSync(join(tmpdir(), "release-pins-"));
  try {
    for (const path of [
      "Dockerfile",
      "go.mod",
      "release",
      "scripts",
      ".github",
    ]) {
      cpSync(join(repositoryRoot, path), join(root, path), { recursive: true });
    }
    edit(root);
    const command =
      "try { & $env:PINS_SCRIPT -RepositoryRoot $env:PINS_ROOT } catch { [Console]::Error.WriteLine($_.Exception.Message); exit 1 }";
    return spawnSync(
      "pwsh",
      ["-NoProfile", "-NonInteractive", "-Command", command],
      {
        encoding: "utf8",
        env: {
          ...process.env,
          PINS_SCRIPT: join(root, "scripts", "Test-ReleasePins.ps1"),
          PINS_ROOT: root,
        },
      },
    );
  } finally {
    rmSync(root, {
      recursive: true,
      force: true,
      maxRetries: 3,
      retryDelay: 100,
    });
  }
}

function rewrite(path, from, to) {
  const source = readFileSync(path, "utf8");
  assert.ok(source.includes(from), `${path} does not contain ${from}`);
  writeFileSync(path, source.replaceAll(from, to));
}

function workflows(root) {
  const directory = join(root, ".github", "workflows");
  return readdirSync(directory)
    .filter((name) => name.endsWith(".yml"))
    .map((name) => join(directory, name));
}

function workflowsUsingPinnedAction(root) {
  const paths = workflows(root).filter((path) =>
    readFileSync(path, "utf8").includes(pinnedAction),
  );
  assert.ok(
    paths.length > 1,
    "expected docker/build-push-action in more than one workflow",
  );
  return paths;
}

test("first-party refs at main and vendor tags need no pin", () => {
  const result = checkPins(() => {});
  assert.equal(result.status, 0, result.stderr + result.stdout);
});

test("a grouped Action bump passes without a manifest edit", () => {
  const result = checkPins((root) => {
    for (const path of workflowsUsingPinnedAction(root)) {
      rewrite(path, pinnedAction, bumpedAction);
    }
  });
  assert.equal(result.status, 0, result.stderr + result.stdout);
});

test("a runner image bump passes without a manifest edit", () => {
  const result = checkPins((root) => {
    rewrite(
      join(root, "Dockerfile"),
      runnerFrom,
      `FROM ghcr.io/actions/actions-runner:999.0.0@sha256:${"b".repeat(64)}`,
    );
  });
  assert.equal(result.status, 0, result.stderr + result.stdout);
});

test("uses of one Action that name different releases fail with their locations", () => {
  const result = checkPins((root) => {
    rewrite(workflowsUsingPinnedAction(root)[0], pinnedAction, bumpedAction);
  });
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr + result.stdout,
    /\.yml:\d+ pins docker\/build-push-action@[0-9a-f]{40} # v[0-9.]+, but \S+\.yml:\d+ pins/u,
  );
});

test("an Action pin without a release comment fails with its location", () => {
  const result = checkPins((root) => {
    rewrite(
      workflowsUsingPinnedAction(root)[0],
      pinnedAction,
      pinnedAction.replace(/ # v\S+$/u, ""),
    );
  });
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr + result.stdout,
    /\.yml:\d+ pins docker\/build-push-action without a same-line '# vX\.Y\.Z' release comment/u,
  );
});

test("re-adding a retired zizmor pin to release/dependencies.json fails", () => {
  const result = checkPins((root) => {
    const manifestPath = join(root, "release", "dependencies.json");
    const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
    manifest.zizmor = {
      version: "1.32.0",
      source: "https://github.com/zizmorcore/zizmor/releases/tag/v1.32.0",
    };
    writeFileSync(manifestPath, `${JSON.stringify(manifest, null, 2)}\n`);
  });
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr + result.stdout,
    /release\/dependencies\.json must not record zizmor/u,
  );
});

test("re-adding a retired actionlint pin to release/dependencies.json fails", () => {
  const result = checkPins((root) => {
    const manifestPath = join(root, "release", "dependencies.json");
    const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
    manifest.actionlint = {
      version: "1.7.12",
      source: "https://github.com/rhysd/actionlint/releases/tag/v1.7.12",
    };
    writeFileSync(manifestPath, `${JSON.stringify(manifest, null, 2)}\n`);
  });
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr + result.stdout,
    /release\/dependencies\.json must not record actionlint/u,
  );
});

test("a Dockerfile NODE_SHA256 mismatch against release/dependencies.json fails", () => {
  const result = checkPins((root) => {
    const manifestPath = join(root, "release", "dependencies.json");
    const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
    manifest.node.linuxX64ArchiveSha256 = "0".repeat(64);
    writeFileSync(manifestPath, `${JSON.stringify(manifest, null, 2)}\n`);
  });
  assert.notEqual(result.status, 0);
  assert.match(
    result.stderr + result.stdout,
    /Dockerfile dependency pin disagrees with release\/dependencies\.json: ARG NODE_SHA256=/u,
  );
});

test("a Dockerfile GO_SHA256 or UV_SHA256 mismatch against release/dependencies.json fails", () => {
  for (const [tool, field, arg] of [
    ["go", "linuxAmd64ArchiveSha256", "GO_SHA256"],
    ["uv", "linuxX64ArchiveSha256", "UV_SHA256"],
  ]) {
    const result = checkPins((root) => {
      const manifestPath = join(root, "release", "dependencies.json");
      const manifest = JSON.parse(readFileSync(manifestPath, "utf8"));
      manifest[tool][field] = "0".repeat(64);
      writeFileSync(manifestPath, `${JSON.stringify(manifest, null, 2)}\n`);
    });
    assert.notEqual(result.status, 0);
    assert.match(
      result.stderr + result.stdout,
      new RegExp(
        `Dockerfile dependency pin disagrees with release\\/dependencies\\.json: ARG ${arg}=`,
        "u",
      ),
    );
  }
});
