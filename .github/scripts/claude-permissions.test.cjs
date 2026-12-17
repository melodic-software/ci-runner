"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join, resolve } = require("node:path");
const test = require("node:test");

const repositoryRoot = resolve(__dirname, "..", "..");

const REQUIRED_DENY_RULES = [
  "Read(./.env)",
  "Read(./.env.*)",
  "Read(./secrets/**)",
  "Read(**/*.key)",
  "Read(**/*.pem)",
  "Read(**/id_rsa)",
  "Bash(git push --force *)",
  "Bash(git push --force)",
  "Bash(git push -f *)",
  "Bash(git push -f)",
  "Bash(git reset --hard *)",
  "Bash(git reset --hard)",
  "Bash(git clean -f *)",
  "Bash(git clean -fd *)",
];

const FORBIDDEN_ASK_RULES = ["Bash(git push *)"];

function assertClaudePermissionsContract(settings) {
  assert.ok(
    settings && typeof settings === "object" && settings.permissions,
    ".claude/settings.json must declare a permissions block",
  );
  const deny = settings.permissions.deny;
  assert.ok(
    Array.isArray(deny),
    ".claude/settings.json permissions.deny must be an array",
  );
  const missing = REQUIRED_DENY_RULES.filter((rule) => !deny.includes(rule));
  assert.deepEqual(
    missing,
    [],
    `.claude/settings.json permissions.deny is missing required baseline rules: ${missing.join(", ")}`,
  );

  const ask = Array.isArray(settings.permissions.ask)
    ? settings.permissions.ask
    : [];
  const forbidden = FORBIDDEN_ASK_RULES.filter((rule) => ask.includes(rule));
  assert.deepEqual(
    forbidden,
    [],
    `.claude/settings.json permissions.ask must not include unattended-lane blockers: ${forbidden.join(", ")}`,
  );
}

test(".claude/settings.json enforces the D5 baseline permissions.deny floor without a git push ask rule", () => {
  const settings = JSON.parse(
    readFileSync(join(repositoryRoot, ".claude", "settings.json"), "utf8"),
  );
  assertClaudePermissionsContract(settings);
});

test("permissions drift contract fails when a deny rule is dropped or git push ask rule is added", () => {
  const baseline = { permissions: { deny: [...REQUIRED_DENY_RULES] } };
  assert.doesNotThrow(() => assertClaudePermissionsContract(baseline));

  const missingPem = {
    permissions: {
      deny: REQUIRED_DENY_RULES.filter((rule) => rule !== "Read(**/*.pem)"),
    },
  };
  assert.throws(
    () => assertClaudePermissionsContract(missingPem),
    /Read\(\*\*\/\*\.pem\)/u,
  );

  const withPushAsk = {
    permissions: { deny: [...REQUIRED_DENY_RULES], ask: ["Bash(git push *)"] },
  };
  assert.throws(
    () => assertClaudePermissionsContract(withPushAsk),
    /Bash\(git push \*\)/u,
  );
});

test("docs/conventions/harness-config.yaml keeps the allow-completeness and baseline-ask-rules suppressions", () => {
  const harnessConfig = readFileSync(
    join(repositoryRoot, "docs", "conventions", "harness-config.yaml"),
    "utf8",
  );
  for (const claim of [
    'claim: "missing-pattern:Bash(git push *)"',
    'claim: "missing-allow:git commit"',
    'claim: "missing-allow:git fetch"',
    'claim: "missing-allow:git stash"',
  ]) {
    assert.ok(
      harnessConfig.includes(claim),
      `docs/conventions/harness-config.yaml is missing suppression ${claim}`,
    );
  }
});
