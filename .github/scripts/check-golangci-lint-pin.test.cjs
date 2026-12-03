"use strict";

const assert = require("node:assert/strict");
const { mkdtempSync, mkdirSync, readFileSync, rmSync, writeFileSync } = require("node:fs");
const { tmpdir } = require("node:os");
const { join, resolve } = require("node:path");
const test = require("node:test");

const { parseCiWorkflowPin, parseLocalPin, verifyPin } = require("./check-golangci-lint-pin.cjs");

const repositoryRoot = resolve(__dirname, "..", "..");
const currentPin = parseLocalPin(
  readFileSync(join(repositoryRoot, "scripts", "install-golangci-lint.sh"), "utf8"),
);

function withTempWorkflow(workflowContent, scriptVersion, fn) {
  const dir = mkdtempSync(join(tmpdir(), "golangci-lint-pin-"));
  try {
    const workflowPath = join(dir, "pr-run-checks-go.yml");
    writeFileSync(workflowPath, workflowContent);
    let scriptPath;
    if (scriptVersion !== undefined) {
      mkdirSync(join(dir, "scripts"), { recursive: true });
      scriptPath = join(dir, "scripts", "install-golangci-lint.sh");
      writeFileSync(scriptPath, `#!/usr/bin/env bash\nGOLANGCI_LINT_VERSION="${scriptVersion}"\n`);
    }
    return fn({ workflowPath, scriptPath });
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

test("parseLocalPin reads the single GOLANGCI_LINT_VERSION assignment", () => {
  assert.equal(parseLocalPin('#!/usr/bin/env bash\nGOLANGCI_LINT_VERSION="9.99.0"\n'), "9.99.0");
  assert.throws(() => parseLocalPin("echo no pin\n"), /Expected exactly one/u);
});

test("parseCiWorkflowPin reads consistent GOLANGCI_LINT_VERSION lines and rejects drift", () => {
  assert.equal(
    parseCiWorkflowPin("    env:\n      GOLANGCI_LINT_VERSION: 9.99.0\n      GOLANGCI_LINT_VERSION: 9.99.0\n"),
    "9.99.0",
  );
  assert.throws(
    () => parseCiWorkflowPin("      GOLANGCI_LINT_VERSION: 9.98.0\n      GOLANGCI_LINT_VERSION: 9.99.0\n"),
    /Inconsistent GOLANGCI_LINT_VERSION/u,
  );
});

test("verifyPin passes when local script matches workflow pin", async () => {
  await withTempWorkflow(
    `      GOLANGCI_LINT_VERSION: ${currentPin}\n      GOLANGCI_LINT_VERSION: ${currentPin}\n`,
    undefined,
    async ({ workflowPath }) => {
      const result = await verifyPin({
        repoRoot: repositoryRoot,
        ciWorkflowPath: workflowPath,
      });
      assert.equal(result.localVersion, currentPin);
      assert.equal(result.ciVersion, currentPin);
    },
  );
});

test("verifyPin fails on a deliberately wrong pin", async () => {
  await withTempWorkflow(
    "      GOLANGCI_LINT_VERSION: 9.99.0\n",
    "9.98.0",
    async ({ workflowPath, scriptPath }) => {
      await assert.rejects(
        () =>
          verifyPin({
            repoRoot: repositoryRoot,
            scriptPath,
            ciWorkflowPath: workflowPath,
          }),
        /golangci-lint pin mismatch: scripts\/install-golangci-lint\.sh pins 9\.98\.0, but ci-workflows main pr-run-checks-go\.yml pins 9\.99\.0/u,
      );
    },
  );
});
