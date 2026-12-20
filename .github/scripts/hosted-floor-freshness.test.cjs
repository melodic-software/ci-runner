"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join, resolve } = require("node:path");
const { spawnSync } = require("node:child_process");
const test = require("node:test");

const repoRoot = resolve(__dirname, "..", "..");
const pinSources = join(repoRoot, "scripts", "ReleasePinSources.ps1");
const freshnessScript = join(
  repoRoot,
  "scripts",
  "Test-DependencyFreshness.ps1",
);

function isBehindFloor(pinned, floor) {
  const command = [
    ". $env:PIN_SOURCES",
    "Test-VersionBehindFloor $env:PINNED $env:FLOOR | ConvertTo-Json -Compress",
  ].join("\n");
  const result = spawnSync(
    "pwsh",
    ["-NoProfile", "-NonInteractive", "-Command", command],
    {
      encoding: "utf8",
      env: {
        ...process.env,
        PIN_SOURCES: pinSources,
        PINNED: pinned,
        FLOOR: floor,
      },
    },
  );
  assert.equal(result.status, 0, result.stderr);
  return JSON.parse(result.stdout);
}

test("pinned version behind hosted floor reports drift", () => {
  assert.equal(isBehindFloor("2.105.0", "2.106.0"), true);
  assert.equal(isBehindFloor("2.9.0", "2.10.0"), true);
  assert.equal(isBehindFloor("7.6.9", "7.6.10"), true);
});

test("pinned version equal to hosted floor does not report drift", () => {
  assert.equal(isBehindFloor("2.106.0", "2.106.0"), false);
  assert.equal(isBehindFloor("7.6.10", "7.6.10"), false);
});

test("pinned version ahead of hosted floor does not report drift", () => {
  assert.equal(isBehindFloor("2.108.0", "2.106.0"), false);
  assert.equal(isBehindFloor("2.10.0", "2.9.0"), false);
  assert.equal(isBehindFloor("7.7.1", "7.6.10"), false);
});

test("freshness monitor gates both hosted-image floor checks on Test-VersionBehindFloor", () => {
  const source = readFileSync(freshnessScript, "utf8");
  assert.match(
    source,
    /if\s*\(Test-VersionBehindFloor\s+\$dependencies\.powerShell\.version\s+\$hostedPowerShellVersion\)/u,
  );
  assert.match(
    source,
    /if\s*\(Test-VersionBehindFloor\s+\$dependencies\.gh\.version\s+\$hostedGhVersion\)/u,
  );
});
