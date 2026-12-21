"use strict";

const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");

const repositoryRoot = path.resolve(__dirname, "..", "..");

function readRepoFile(...segments) {
  return fs.readFileSync(path.join(repositoryRoot, ...segments), "utf8");
}

function jobBlock(source, name) {
  const lines = source.split(/\r?\n/u);
  const start = lines.indexOf(`  ${name}:`);
  assert.notEqual(start, -1, `workflow job ${name} is missing`);
  const next = lines.findIndex(
    (line, index) => index > start && /^ {2}[A-Za-z0-9_-]+:\s*$/u.test(line),
  );
  return lines.slice(start + 1, next === -1 ? lines.length : next);
}

function nestedMapping(lines, name) {
  const start = lines.indexOf(`    ${name}:`);
  assert.notEqual(start, -1, `${name} mapping is missing`);
  const entries = [];
  for (const line of lines.slice(start + 1)) {
    if (/^ {4}\S/u.test(line)) {
      break;
    }
    const match = /^ {6}([A-Za-z0-9_-]+):\s*(\S+?)(?:\s+#.*)?$/u.exec(line);
    if (match) {
      entries.push([match[1], match[2]]);
    }
  }
  return Object.fromEntries(entries);
}

test("release workflow uses a single non-cancelling maximal concurrency queue and read-only top-level permissions", () => {
  const source = readRepoFile(
    ".github",
    "workflows",
    "release-publish-image.yml",
  );
  assert.match(source, /^permissions:\r?\n {2}contents: read$/mu);
  assert.match(
    source,
    /^concurrency:\r?\n(?: {2}#.*\r?\n)* {2}group: release\r?\n {2}cancel-in-progress: false\r?\n {2}queue: max$/mu,
  );
});

test("release workflow enforces least-privilege per-job permissions and stage ordering", () => {
  const source = readRepoFile(
    ".github",
    "workflows",
    "release-publish-image.yml",
  );

  const verify = jobBlock(source, "verify");
  assert.deepEqual(nestedMapping(verify, "permissions"), { contents: "read" });
  const verifyText = verify.join("\n");
  for (const required of [
    "Test-ReleasePins.ps1",
    "Test-DependencyFreshness.ps1",
    "go test -race ./...",
    "verify-worker-image.sh",
    "GOOS: windows",
    "bash .github/scripts/release-verify-ancestry.sh",
    "bash .github/scripts/release-resolve-zizmor-config.sh",
  ]) {
    assert.ok(
      verifyText.includes(required),
      `verify job missing required check: ${required}`,
    );
  }
  const verifyAncestryScript = readRepoFile(
    ".github",
    "scripts",
    "release-verify-ancestry.sh",
  );
  assert.ok(
    verifyAncestryScript.includes("skip-checks:"),
    "verify ancestry script missing skip-checks guard",
  );
  const resolveZizmorScript = readRepoFile(
    ".github",
    "scripts",
    "release-resolve-zizmor-config.sh",
  );
  assert.ok(
    resolveZizmorScript.includes(
      "for candidate in .github/zizmor.yaml .github/zizmor.yml; do",
    ),
    "resolve zizmor script missing standards zizmor config lookup",
  );

  const publish = jobBlock(source, "publish-evidence");
  assert.ok(
    publish.includes("    needs: verify"),
    "publish-evidence must depend on verify",
  );
  assert.ok(
    publish.some((line) => line.includes("github.ref_type == 'tag'")),
    "publish-evidence must run only on tag pushes",
  );
  assert.deepEqual(nestedMapping(publish, "permissions"), {
    contents: "write",
    packages: "write",
    attestations: "write",
    "artifact-metadata": "write",
    "id-token": "write",
  });

  const promote = jobBlock(source, "promote-image");
  assert.ok(
    promote.includes("    needs: publish-evidence"),
    "promote-image must depend on publish-evidence",
  );
  assert.deepEqual(nestedMapping(promote, "permissions"), {
    contents: "read",
    packages: "write",
  });
});

test("release workflow publishes untagged digest first, requires storage record, and sandboxes Syft", () => {
  const source = readRepoFile(
    ".github",
    "workflows",
    "release-publish-image.yml",
  );
  const publishText = jobBlock(source, "publish-evidence").join("\n");

  assert.match(publishText, /push-by-digest=true/u);
  assert.match(publishText, /create-storage-record:\s*true/u);
  assert.match(
    publishText,
    /STORAGE_RECORD_IDS:\s*\$\{\{\s*steps\.worker-attestation\.outputs\.storage-record-ids\s*\}\}/u,
  );
  assert.match(
    publishText,
    /\[\[\s*"\$STORAGE_RECORD_IDS"\s*=~\s*\^\[0-9\]\+\(,\[0-9\]\+\)\*\$\s*\]\]/u,
  );

  assert.ok(
    publishText.includes(
      "bash .github/scripts/release-generate-controller-sbom.sh",
    ),
    "publish-evidence must invoke release-generate-controller-sbom.sh",
  );
  const syftScript = readRepoFile(
    ".github",
    "scripts",
    "release-generate-controller-sbom.sh",
  );
  for (const flag of [
    "--network none",
    "--read-only",
    "--cap-drop ALL",
    "--security-opt no-new-privileges",
    '--volume "$PWD/dist/stage:/scan:ro"',
  ]) {
    assert.ok(
      syftScript.includes(flag),
      `Syft container invocation missing sandbox flag: ${flag}`,
    );
  }

  const promoteText = jobBlock(source, "promote-image").join("\n");
  assert.match(
    promoteText,
    /VERSION_REFERENCE:\s*ghcr\.io\/\$\{\{\s*github\.repository\s*\}\}:\$\{\{\s*github\.ref_name\s*\}\}/u,
  );
  assert.match(
    promoteText,
    /SOURCE_REFERENCE:\s*ghcr\.io\/\$\{\{\s*github\.repository\s*\}\}:sha-\$\{\{\s*github\.sha\s*\}\}/u,
  );
});

test("release workflow, PR workflow, and Dockerfile never deploy or promote a mutable latest tag", () => {
  for (const segments of [
    ["Dockerfile"],
    [".github", "workflows", "release-publish-image.yml"],
    [".github", "workflows", "pr-require-checks.yml"],
  ]) {
    const content = readRepoFile(...segments);
    assert.doesNotMatch(
      content,
      /:latest\b/u,
      `${segments.join("/")} must not reference a mutable :latest tag`,
    );
  }
});

test("freshness policy defaults and scheduled drift workflow permissions match contract", () => {
  const freshnessScript = readRepoFile(
    "scripts",
    "Test-DependencyFreshness.ps1",
  );
  assert.match(freshnessScript, /\$HardFailAfterDays\s*=\s*14\b/u);
  assert.match(freshnessScript, /\$RunnerCooldownDays\s*=\s*3\b/u);
  assert.match(freshnessScript, /\$RunnerMajorCooldownDays\s*=\s*7\b/u);
  assert.match(freshnessScript, /\$RunnerDeprecationLeadDays\s*=\s*14\b/u);

  const issueScript = readRepoFile(
    "scripts",
    "Update-DependencyDriftIssue.ps1",
  );
  assert.match(issueScript, /\$PromotionTargetDays\s*=\s*7\b/u);

  const maintenanceWorkflow = readRepoFile(
    ".github",
    "workflows",
    "maintenance-check-dependency-freshness.yml",
  );
  assert.match(maintenanceWorkflow, /^permissions:\s*\{\}$/mu);
  assert.deepEqual(
    nestedMapping(
      jobBlock(maintenanceWorkflow, "check-dependency-freshness"),
      "permissions",
    ),
    {
      contents: "read",
    },
  );
  assert.deepEqual(
    nestedMapping(
      jobBlock(maintenanceWorkflow, "file-dependency-drift-issue"),
      "permissions",
    ),
    {
      contents: "read",
      issues: "write",
    },
  );
});
