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

function captures(lines, pattern) {
  return lines.map((line) => pattern.exec(line)).filter((match) => match !== null);
}

function directMappingKeys(lines) {
  return captures(lines, /^ {4}([A-Za-z0-9_-]+):(?:\s.*)?$/u).map((match) => match[1]);
}

function nestedLines(lines, name, kind) {
  const start = lines.indexOf(`    ${name}:`);
  assert.notEqual(start, -1, `${name} ${kind} is missing`);
  const nested = lines.slice(start + 1);
  const end = nested.findIndex((line) => /^ {4}\S/u.test(line));
  return end === -1 ? nested : nested.slice(0, end);
}

function nestedMapping(lines, name) {
  const entries = captures(
    nestedLines(lines, name, "mapping"),
    /^ {6}([A-Za-z0-9_-]+):\s*(\S.*)$/u,
  );
  return Object.fromEntries(entries.map((match) => [match[1], match[2]]));
}

function directList(lines, name) {
  return captures(nestedLines(lines, name, "list"), /^ {6}-\s+(\S+)$/u).map((match) => match[1]);
}

function reportOptions(block) {
  const start = block.indexOf("          options-json: |");
  assert.notEqual(
    start,
    -1,
    "job ci-status in .github/workflows/pr-require-checks.yml must pass `options-json: |` to report-ci-status, because CI Status reads every job result from it. Fix: restore the block. Not a fix: editing this test.",
  );
  const options = block.slice(start + 1).join("\n");
  return JSON.parse(options.replace(/\$\{\{ toJSON\(needs\) \}\}/u, '"every job"'));
}

test("pr-run-checks-go uses the exact reusable caller contract", () => {
  const block = jobBlock(workflowSource("pr-require-checks.yml"), "pr-run-checks-go");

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

test("run-checks leaves the shared workflow audit on", () => {
  const block = jobBlock(workflowSource("pr-require-checks.yml"), "run-checks");
  const options = nestedMapping(block, "with")["options-json"] ?? "";
  assert.doesNotMatch(
    options,
    /"zizmor":/u,
    "options-json of job run-checks in .github/workflows/pr-require-checks.yml must not set `zizmor`: the shared default turns it on, and no other job runs zizmor, the actions.lock check, the workflow schemas and the workflow policies. Fix: delete the key and correct what the audit reports. Not a fix: editing this test.",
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
  for (const duplicate of ["go test", "go vet", "go mod", "govulncheck", "golangci-lint"]) {
    assert.ok(!crossBuild.includes(duplicate), `cross-build must not duplicate ${duplicate}`);
  }

  const fuzzWorkflow = workflowSource("on-schedule-fuzz-go.yml");
  assert.match(fuzzWorkflow, /^ {2}schedule:$/mu);
  assert.doesNotMatch(source, /^ {2}fuzz-go:\s*$/mu);
  assert.doesNotMatch(source, /^ {2}push:\s*$/mu);
  assert.match(source, /^ {2}schedule:\s*$/mu);
  assert.match(source, /^ {2}merge_group:\r?\n {4}types:\s*\[checks_requested\]$/mu);
  const fuzz = jobBlock(fuzzWorkflow, "fuzz-go").join("\n");
  assert.match(fuzz, /^ {4}runs-on: ubuntu-24\.04-arm$/mu);
  assert.equal((fuzz.match(/-fuzztime=30s/gmu) ?? []).length, 2);
});

test("ci-status is the stable gateway for every Go lane", () => {
  const source = workflowSource("pr-require-checks.yml");
  const block = jobBlock(source, "ci-status");
  const jobs = [
    "detect-changes",
    "run-checks",
    "test-policy-contracts",
    "pr-run-checks-go",
    "build-go-windows",
    "build-worker-image",
    "review-dependencies",
  ];
  assert.deepEqual(directList(block, "needs"), jobs);

  const filterGroupOfJob = Object.fromEntries(
    jobs.flatMap((job) =>
      captures(jobBlock(source, job), /^ {4}if: .*outputs\.skipped, ',([a-z-]+),'\)/u).map(
        ([, group]) => [job, group],
      ),
    ),
  );
  assert.deepEqual(
    reportOptions(block),
    {
      "needs-status": "every job",
      "scope-job": "detect-changes",
      "scope-map": filterGroupOfJob,
      "event-sanctioned-skips": {
        merge_group: ["review-dependencies"],
        schedule: ["review-dependencies"],
        workflow_dispatch: ["review-dependencies"],
      },
    },
    "options-json of job ci-status in .github/workflows/pr-require-checks.yml must let a job pass as skipped only when that job's own `if` skipped it. Fix: give scope-map exactly one entry for each job whose `if` reads a filter group, naming that group. Not a fix: listing the job under event-sanctioned-skips, or changing this assertion.",
  );
  assert.deepEqual(
    filterGroupOfJob,
    {
      "pr-run-checks-go": "go",
      "build-go-windows": "go",
      "build-worker-image": "worker-image",
    },
    "the filter groups that the `if` lines in .github/workflows/pr-require-checks.yml read have changed. Fix: restore the `if` of the job in the diff; for a new job that a filter group may skip, add the job to this list. Not a fix: removing a job from this list.",
  );
  assert.ok(block.includes("    name: CI Status"));
  assert.ok(block.includes("    if: always()"));
});

test("ci-status uses read-only pure lane aggregation via report-ci-status", () => {
  const block = jobBlock(workflowSource("pr-require-checks.yml"), "ci-status");
  const report = block.indexOf("        id: report");
  assert.notEqual(report, -1, "the report-ci-status step must carry id: report");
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

test("automation.json does not weaken the required check settings", () => {
  const { ratchets, runChecks, staticAnalysis } = JSON.parse(
    fs.readFileSync(path.join(repositoryRoot, "automation.json"), "utf8"),
  ).checks;

  for (const tool of ["ast-grep", "biome"]) {
    assert.equal(
      staticAnalysis?.tools?.[tool]?.mode,
      "enforcing",
      `automation.json must set checks.staticAnalysis.tools.${tool}.mode to "enforcing", because the shared default is weaker. Fix: set it and correct what the check then reports. Not a fix: deleting the setting, or editing this test.`,
    );
  }

  for (const [setting, value, required] of [
    ["staticAnalysis.mode", staticAnalysis?.mode, "enforcing"],
    ["ratchets.mode", ratchets?.mode, "enforcing"],
    ["runChecks.policyRatchetsMode", runChecks?.policyRatchetsMode, "enforcing"],
    ["ratchets.requireShaPins", ratchets?.requireShaPins, "error"],
    ["ratchets.requireJobTimeout", ratchets?.requireJobTimeout, "error"],
  ]) {
    assert.ok(
      value === undefined || value === required,
      `automation.json checks.${setting} is ${JSON.stringify(value)}, which is weaker than the shared default ${JSON.stringify(required)}. Fix: delete the setting and correct what the check then reports. Not a fix: editing this test.`,
    );
  }

  for (const [name, value] of Object.entries(runChecks ?? {})) {
    assert.notEqual(
      value,
      false,
      `automation.json checks.runChecks.${name} is false, which switches a check off. Fix: set it to true and correct what the check then reports. Not a fix: editing this test.`,
    );
  }
});

test("uploaded artifacts expire after a bounded number of days", () => {
  for (const [workflow, expectedDays] of [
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
  assert.match(
    workerBuild,
    /^ {4}runs-on: \$\{\{ vars\.RUNNER_ROLE_BUILD \|\| 'ubuntu-24\.04' \}\}$/mu,
  );
  assert.match(workerBuild, /^ {10}cache-from: type=gha$/mu);
  assert.match(
    workerBuild,
    /^ {10}cache-to: \$\{\{ contains\(',push,schedule,workflow_dispatch,', format\(',\{0\},', github\.event_name\)\) && github\.ref == 'refs\/heads\/main' && 'type=gha,mode=max' \|\| '' \}\}$/mu,
  );

  const policyContracts = jobBlock(prChecks, "test-policy-contracts").join("\n");
  assert.match(policyContracts, /^ {4}runs-on: ubuntu-24\.04-arm$/mu);
  assert.match(policyContracts, /^ {4}cache-mode: none$/mu);
  assert.doesNotMatch(policyContracts, /actions\/setup-go/u);

  const crossBuild = jobBlock(prChecks, "build-go-windows").join("\n");
  assert.doesNotMatch(crossBuild, /^ {4}cache-mode:\s*(?:none|read)$/mu);
  assert.match(crossBuild, /^ {10}cache: true$/mu);

  const fuzz = jobBlock(workflowSource("on-schedule-fuzz-go.yml"), "fuzz-go").join("\n");
  assert.doesNotMatch(fuzz, /^ {4}cache-mode:\s*(?:none|read)$/mu);
  assert.match(fuzz, /^ {10}cache: true$/mu);
});
