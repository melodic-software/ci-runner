const assert = require("node:assert/strict");
const fs = require("node:fs");
const path = require("node:path");
const test = require("node:test");

const repositoryRoot = path.resolve(__dirname, "..", "..");
const workflowDirectory = path.join(repositoryRoot, ".github", "workflows");
function workflowSource(name) {
  return fs.readFileSync(path.join(workflowDirectory, name), "utf8");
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

function directMappingKeys(lines) {
  return lines
    .map((line) => /^ {4}([A-Za-z0-9_-]+):(?:\s.*)?$/u.exec(line)?.[1])
    .filter((key) => key !== undefined);
}

function nestedMapping(lines, name) {
  const start = lines.indexOf(`    ${name}:`);
  assert.notEqual(start, -1, `${name} mapping is missing`);
  const entries = [];
  for (const line of lines.slice(start + 1)) {
    if (/^ {4}\S/u.test(line)) {
      break;
    }
    const match = /^ {6}([A-Za-z0-9_-]+):\s*(\S.*)$/u.exec(line);
    if (match) {
      entries.push([match[1], match[2]]);
    }
  }
  return Object.fromEntries(entries);
}

function directList(lines, name) {
  const start = lines.indexOf(`    ${name}:`);
  assert.notEqual(start, -1, `${name} list is missing`);
  const entries = [];
  for (const line of lines.slice(start + 1)) {
    if (/^ {4}\S/u.test(line)) {
      break;
    }
    const match = /^ {6}-\s+(\S+)$/u.exec(line);
    if (match) {
      entries.push(match[1]);
    }
  }
  return entries;
}

test("pr-run-checks-go uses the exact reusable caller contract", () => {
  const block = jobBlock(
    workflowSource("pr-require-checks.yml"),
    "pr-run-checks-go",
  );

  assert.deepEqual(
    directMappingKeys(block),
    ["name", "needs", "if", "permissions", "uses", "with"],
    "pr-run-checks-go must not add a runner, caller secrets, or undeclared inputs",
  );
  assert.ok(
    block.includes("    needs: detect-changes"),
    "pr-run-checks-go must depend on detect-changes for docs-only PR gating",
  );
  assert.ok(
    block.includes(
      `    if: ${"$"}` +
        "{{ !cancelled() && !contains(needs.detect-changes.outputs.skipped, ',go,') }}",
    ),
    "pr-run-checks-go's condition must keep the detect-changes go filter",
  );
  assert.deepEqual(nestedMapping(block, "permissions"), { contents: "read" });
  assert.deepEqual(nestedMapping(block, "with"), { config: ".golangci.yml" });
  assert.ok(
    block.includes(
      "    uses: melodic-software/ci-workflows/.github/workflows/pr-run-checks-go.yml@main",
    ),
    "pr-run-checks-go must call the first-party reusable workflow at main",
  );
});

test("local Go jobs do not duplicate reusable quality checks", () => {
  const source = workflowSource("pr-require-checks.yml");
  assert.doesNotMatch(source, /^ {2}go:\s*$/mu);
  assert.doesNotMatch(source, /^ {2}go-windows:\s*$/mu);

  const crossBuild = jobBlock(source, "build-go-windows").join("\n");
  assert.match(crossBuild, /^ {4}runs-on: ubuntu-24\.04-arm$/mu);
  assert.match(crossBuild, /^ {10}GOOS: windows$/mu);
  assert.equal((crossBuild.match(/^ {10}go build /gmu) ?? []).length, 2);
  for (const duplicate of [
    "go test",
    "go vet",
    "go mod",
    "govulncheck",
    "golangci-lint",
  ]) {
    assert.ok(
      !crossBuild.includes(duplicate),
      `cross-build must not duplicate ${duplicate}`,
    );
  }

  const fuzzWorkflow = workflowSource("on-schedule-fuzz-go.yml");
  assert.match(fuzzWorkflow, /^ {2}schedule:$/mu);
  assert.doesNotMatch(source, /^ {2}fuzz-go:\s*$/mu);
  assert.doesNotMatch(source, /^ {2}push:\s*$/mu);
  assert.match(source, /^ {2}schedule:\s*$/mu);
  assert.match(
    source,
    /^ {2}merge_group:\r?\n {4}types:\s*\[checks_requested\]$/mu,
  );
  const fuzz = jobBlock(fuzzWorkflow, "fuzz-go").join("\n");
  assert.match(fuzz, /^ {4}runs-on: ubuntu-24\.04-arm$/mu);
  assert.equal((fuzz.match(/-fuzztime=30s/gmu) ?? []).length, 2);
});

test("ci-status is the stable gateway for every Go lane", () => {
  const block = jobBlock(workflowSource("pr-require-checks.yml"), "ci-status");
  const expectedNeeds = [
    "detect-changes",
    "run-checks",
    "pr-audit-workflows",
    "test-policy-contracts",
    "pr-run-checks-go",
    "build-go-windows",
    "build-worker-image",
    "review-dependencies",
  ];
  assert.deepEqual(directList(block, "needs"), expectedNeeds);

  const results = block
    .map(
      (line) => /\$\{\{ needs\.([A-Za-z0-9_-]+)\.result[ }]/u.exec(line)?.[1],
    )
    .filter((name) => name !== undefined);
  assert.deepEqual(
    results,
    expectedNeeds,
    "ci-status must aggregate every declared dependency once",
  );
  const skipPasses = block
    .map(
      (line) =>
        /\$\{\{ needs\.([A-Za-z0-9_-]+)\.result == 'skipped' && 'success' \|\| needs\.\1\.result \}\}/u.exec(
          line,
        )?.[1],
    )
    .filter((name) => name !== undefined);
  assert.deepEqual(
    skipPasses,
    [
      "pr-run-checks-go",
      "build-go-windows",
      "build-worker-image",
      "review-dependencies",
    ],
    "only path-gated or event-gated lanes may pass a skip",
  );
  assert.ok(
    !block.some((line) => line.includes("treat-skipped-as")),
    "every other skipped lane must fail",
  );
  assert.ok(block.includes("    name: CI Status"));
  assert.ok(block.includes("    if: always()"));
});

test("ci-status uses read-only pure lane aggregation via report-ci-status", () => {
  const block = jobBlock(workflowSource("pr-require-checks.yml"), "ci-status");
  const report = block.indexOf("        id: report");
  assert.notEqual(
    report,
    -1,
    "the report-ci-status step must carry id: report",
  );
  assert.equal(
    block[report - 1],
    "      - name: Aggregate lane results",
    "the writer step keeps its name",
  );
  assert.deepEqual(nestedMapping(block, "permissions"), { contents: "read" });
  assert.ok(
    !block.some((line) => line.includes("rerun-contract-only-siblings")),
    "ci-status must not carry retired rerun-contract-only-siblings",
  );
});

test("on-pull-request-review routes triggers through resolve-pr-review-trigger", () => {
  const source = workflowSource("on-pull-request-review.yml");
  assert.match(source, /^ {2}pull_request:$/mu);
  assert.doesNotMatch(source, /^\s*pull_request_target:/mu);

  const resolveBlock = jobBlock(source, "resolve-review-trigger");
  assert.ok(
    resolveBlock.includes("    needs: [verify-trigger]"),
    "resolve-review-trigger must depend on verify-trigger",
  );
  const resolveText = resolveBlock.join("\n");
  assert.match(
    resolveText,
    /^ {4}runs-on: ubuntu-slim$/mu,
    "resolve-review-trigger must run on ubuntu-slim",
  );
  assert.doesNotMatch(
    resolveText,
    /^ {4}concurrency:/mu,
    "resolve-review-trigger must not declare a dead run_id concurrency block",
  );
  assert.match(
    resolveText,
    /uses:\s+melodic-software\/ci-workflows\/\.github\/actions\/resolve-pr-review-trigger@main/u,
    "resolve-review-trigger must delegate to resolve-pr-review-trigger@main",
  );

  const reviewBlock = jobBlock(source, "review-pull-request");
  assert.ok(
    reviewBlock.includes("    needs: [verify-trigger, resolve-review-trigger]"),
    "review-pull-request must depend on verify-trigger and resolve-review-trigger",
  );
  const reviewText = reviewBlock.join("\n");
  assert.match(
    reviewText,
    /if: \$\{\{ !cancelled\(\) && needs\.resolve-review-trigger\.outputs\.proceed == 'true' \}\}/u,
    "review-pull-request must gate solely on resolve-review-trigger proceed output",
  );
  const inputs = nestedMapping(reviewBlock, "with");
  assert.match(
    inputs["head-sha"],
    /needs\.resolve-review-trigger\.outputs\.head-sha/u,
  );
  const brokerUrl = inputs["broker-url"] ?? inputs["options-json"] ?? "";
  const brokerAudience =
    inputs["broker-audience"] ?? inputs["options-json"] ?? "";
  assert.match(
    brokerUrl,
    inputs["broker-url"]
      ? /^\$\{\{ vars\.LANES_BROKER_URL \}\}$/u
      : /"broker-url":.*vars\.LANES_BROKER_URL\b/u,
    "review-pull-request must pass vars.LANES_BROKER_URL via broker-url or options-json",
  );
  assert.match(
    brokerAudience,
    inputs["broker-audience"]
      ? /^\$\{\{ vars\.LANES_BROKER_AUDIENCE \}\}$/u
      : /"broker-audience":.*vars\.LANES_BROKER_AUDIENCE\b/u,
    "review-pull-request must pass vars.LANES_BROKER_AUDIENCE via broker-audience or options-json",
  );
});

test("automation.json does not weaken the required check settings", () => {
  const { ratchets, staticAnalysis } = JSON.parse(
    fs.readFileSync(path.join(repositoryRoot, "automation.json"), "utf8"),
  ).checks;
  for (const [setting, value, required] of [
    ["ratchets.mode", ratchets?.mode, "enforcing"],
    ["ratchets.requireShaPins", ratchets?.requireShaPins, "error"],
    ["ratchets.requireJobTimeout", ratchets?.requireJobTimeout, "error"],
    ["staticAnalysis.mode", staticAnalysis?.mode, "enforcing"],
  ]) {
    assert.ok(
      value === undefined || value === required,
      `automation.json checks.${setting} is ${JSON.stringify(value)}, which is weaker than the required "${required}". Fix: set it to "${required}" and correct what the check then reports. Not a fix: editing this test.`,
    );
  }
});

test("uploaded artifacts expire after a bounded number of days", () => {
  for (const [workflow, expectedDays] of [
    ["maintenance-bump-pinned-versions.yml", "30"],
    ["on-schedule-fuzz-go.yml", "7"],
    ["release-publish-image.yml", "30"],
  ]) {
    const content = workflowSource(workflow);
    assert.match(
      content,
      new RegExp(
        `actions/upload-artifact@(?:[0-9a-f]{40}|v[0-9]+)[\\s\\S]*?retention-days:\\s*${expectedDays}\\b`,
        "u",
      ),
      `${workflow} must declare retention-days: ${expectedDays} on upload-artifact`,
    );
  }
});

test("PR and scheduled workflows restrict BuildKit cache writes to main and allow arm64 Go cache writes", () => {
  const prChecks = workflowSource("pr-require-checks.yml");

  const workerBuild = jobBlock(prChecks, "build-worker-image").join("\n");
  assert.match(workerBuild, /^ {4}runs-on: ubuntu-24\.04$/mu);
  assert.match(workerBuild, /^ {10}cache-from: type=gha$/mu);
  assert.match(
    workerBuild,
    /^ {10}cache-to: \$\{\{ contains\(',push,schedule,workflow_dispatch,', format\(',\{0\},', github\.event_name\)\) && github\.ref == 'refs\/heads\/main' && 'type=gha,mode=max' \|\| '' \}\}$/mu,
  );

  const policyContracts = jobBlock(prChecks, "test-policy-contracts").join(
    "\n",
  );
  assert.match(policyContracts, /^ {4}runs-on: ubuntu-24\.04-arm$/mu);
  assert.match(policyContracts, /^ {4}cache-mode: none$/mu);
  assert.doesNotMatch(policyContracts, /actions\/setup-go/u);

  const crossBuild = jobBlock(prChecks, "build-go-windows").join("\n");
  assert.doesNotMatch(crossBuild, /^ {4}cache-mode:\s*(?:none|read)$/mu);
  assert.match(crossBuild, /^ {10}cache: true$/mu);

  const fuzz = jobBlock(
    workflowSource("on-schedule-fuzz-go.yml"),
    "fuzz-go",
  ).join("\n");
  assert.doesNotMatch(fuzz, /^ {4}cache-mode:\s*(?:none|read)$/mu);
  assert.match(fuzz, /^ {10}cache: true$/mu);
});
