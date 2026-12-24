"use strict";

const assert = require("node:assert/strict");
const { spawnSync } = require("node:child_process");
const { mkdtempSync, readFileSync, rmSync, writeFileSync } = require("node:fs");
const { tmpdir } = require("node:os");
const { delimiter, join, resolve } = require("node:path");
const test = require("node:test");

const repositoryRoot = resolve(__dirname, "..", "..");
const installScript = join(repositoryRoot, "scripts", "install-golangci-lint.sh");
const versionOwner =
  "https://raw.githubusercontent.com/melodic-software/ci-workflows/main/.github/actions/install-golangci-lint/action.yml";
const actionWithVersion = `name: Install
inputs:
  version:
    description: Exact version.
    default: 9.99.0
  sha256:
    description: Digest.
    default: 1.2.3
outputs:
  binary:
    description: Path.
`;

function install(t, curl) {
  const commands = mkdtempSync(join(tmpdir(), "install-golangci-lint-"));
  t.after(() => rmSync(commands, { recursive: true, force: true }));
  for (const [name, body] of [
    ["curl", curl],
    ["go", 'echo "$GOTOOLCHAIN $*"'],
  ]) {
    writeFileSync(join(commands, name), `#!/usr/bin/env bash\n${body}\n`, { mode: 0o755 });
  }
  return spawnSync("bash", [installScript], {
    encoding: "utf8",
    env: { ...process.env, PATH: `${commands}${delimiter}${process.env.PATH}` },
  });
}

function serving(text) {
  return `[[ " $* " == *" ${versionOwner} "* ]] || exit 22\ncat <<'ACTION'\n${text}ACTION`;
}

test("the version default of the ci-workflows action is installed with the Go of go.mod", (t) => {
  const goVersion = /^go (\S+)$/mu.exec(readFileSync(join(repositoryRoot, "go.mod"), "utf8"))[1];
  const run = install(t, serving(actionWithVersion));

  assert.equal(run.status, 0, run.stderr);
  assert.equal(
    run.stdout,
    `go${goVersion} install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v9.99.0\n`,
  );
});

test("nothing is installed when the version cannot be read", (t) => {
  for (const [curl, problem] of [
    [
      "exit 22",
      /cannot download https:\/\/\S+\/action\.yml.*Fix: if curl reports 404, point version_owner .*Not a fix: /u,
    ],
    [
      serving(actionWithVersion.replace("9.99.0", "latest")),
      /no X\.Y\.Z default for its version input \(read 'latest'\)\. Fix: .*Not a fix: /u,
    ],
    [
      serving(actionWithVersion.replace("  version:", "  release:")),
      /no X\.Y\.Z default for its version input \(read ''\)\. Fix: .*Not a fix: /u,
    ],
  ]) {
    const run = install(t, curl);
    assert.equal(run.status, 1);
    assert.equal(run.stdout, "");
    assert.match(run.stderr, problem);
  }
});
