"use strict";

const assert = require("node:assert/strict");
const { readFileSync } = require("node:fs");
const { join, resolve } = require("node:path");
const { spawnSync } = require("node:child_process");
const test = require("node:test");

const repoRoot = resolve(__dirname, "..", "..");
const deprecationScript = join(repoRoot, "scripts", "RunnerDeprecation.ps1");
const freshnessScript = join(
  repoRoot,
  "scripts",
  "Test-DependencyFreshness.ps1",
);
const nowIso = "2026-12-21T12:00:00Z";

function runPwsh(command, env = {}) {
  return spawnSync(
    "pwsh",
    ["-NoProfile", "-NonInteractive", "-Command", command],
    {
      encoding: "utf8",
      env: {
        ...process.env,
        DEPRECATION_SCRIPT: deprecationScript,
        NOW_ISO: nowIso,
        ...env,
      },
    },
  );
}

function evaluatePayload(payload, options = {}) {
  const version = options.version ?? "2.338.0";
  const leadDays = options.leadDays ?? 14;
  const command = [
    "Set-StrictMode -Version Latest",
    "$ErrorActionPreference = 'Stop'",
    ". $env:DEPRECATION_SCRIPT",
    "function Invoke-RestMethod { param($Headers, $Uri) $env:MOCK_PAYLOAD | ConvertFrom-Json }",
    "$headers = @{ Accept = 'application/vnd.github+json'; 'X-GitHub-Api-Version' = '2026-03-10' }",
    "$raw = Get-RunnerVersionDeprecation -Repository 'melodic-software/ci-runner' -Version $env:TEST_VERSION -Headers $headers",
    "$status = Resolve-RunnerDeprecationStatus -Deprecation $raw -PinnedVersion $env:TEST_VERSION -Now ([DateTimeOffset]::Parse($env:NOW_ISO)) -LeadDays ([int]$env:LEAD_DAYS)",
    "$status | ConvertTo-Json -Depth 6 -Compress",
  ].join("\n");
  const run = runPwsh(command, {
    MOCK_PAYLOAD: JSON.stringify(payload),
    TEST_VERSION: version,
    LEAD_DAYS: String(leadDays),
  });
  assert.equal(run.status, 0, run.stderr + run.stdout);
  return JSON.parse(run.stdout);
}

function invokeWithHttpError(statusName, message, headerPairs = {}) {
  const command = [
    "Set-StrictMode -Version Latest",
    "$ErrorActionPreference = 'Stop'",
    ". $env:DEPRECATION_SCRIPT",
    "function Invoke-RestMethod {",
    "  param($Headers, $Uri)",
    "  $response = [System.Net.Http.HttpResponseMessage]::new([System.Net.HttpStatusCode]::$env:HTTP_STATUS)",
    "  $extra = $env:HTTP_HEADERS | ConvertFrom-Json -AsHashtable",
    "  foreach ($entry in $extra.GetEnumerator()) { $null = $response.Headers.TryAddWithoutValidation([string]$entry.Key, [string]$entry.Value) }",
    "  throw [Microsoft.PowerShell.Commands.HttpResponseException]::new($env:HTTP_MESSAGE, $response)",
    "}",
    "$headers = @{ Accept = 'application/vnd.github+json'; 'X-GitHub-Api-Version' = '2026-03-10' }",
    "$raw = Get-RunnerVersionDeprecation -Repository 'melodic-software/ci-runner' -Version '2.339.1' -Headers $headers",
    "$status = Resolve-RunnerDeprecationStatus -Deprecation $raw -PinnedVersion '2.339.1' -Now ([DateTimeOffset]::Parse($env:NOW_ISO)) -LeadDays 14",
    "$status | ConvertTo-Json -Depth 6 -Compress",
  ].join("\n");
  return runPwsh(command, {
    HTTP_STATUS: statusName,
    HTTP_MESSAGE: message,
    HTTP_HEADERS: JSON.stringify(headerPairs),
  });
}

test("active runner version returns active status without drift or cooldown override", () => {
  const result = evaluatePayload(
    {
      runner_version: "2.339.1",
      registration_deprecates_at: null,
      runtime_deprecates_at: null,
    },
    { version: "2.339.1" },
  );
  assert.equal(result.available, true);
  assert.equal(result.status, "active");
  assert.equal(result.overrideCooldown, false);
  assert.equal(result.driftEntry, null);
  assert.equal(result.advisory, null);
});

test("imminent runner deprecation within 14 days emits critical hardFail drift and overrides cooldown", () => {
  const result = evaluatePayload({
    runner_version: "2.338.0",
    registration_deprecates_at: null,
    runtime_deprecates_at: "2027-01-04T12:00:00Z",
  });
  assert.equal(result.status, "imminent");
  assert.equal(result.overrideCooldown, true);
  assert.equal(result.daysRemaining, 14);
  assert.equal(result.driftEntry.dependency, "actions-runner-deprecation");
  assert.equal(result.driftEntry.critical, true);
  assert.equal(result.driftEntry.hardFail, true);
  assert.equal(result.driftEntry.ageDays, 0);
});

test("far-future runner deprecation beyond lead window emits advisory notice only", () => {
  const result = evaluatePayload({
    runner_version: "2.338.0",
    registration_deprecates_at: null,
    runtime_deprecates_at: "2027-01-20T12:00:00Z",
  });
  assert.equal(result.status, "advisory");
  assert.equal(result.overrideCooldown, false);
  assert.equal(result.driftEntry, null);
  assert.match(result.advisory, /2\.338\.0/u);
  assert.match(result.advisory, /14-day/u);
});

test("already-deprecated runner version emits critical hardFail drift with elapsed ageDays", () => {
  const result = evaluatePayload(
    {
      runner_version: "2.335.0",
      registration_deprecates_at: null,
      runtime_deprecates_at: "2026-12-11T12:00:00Z",
    },
    { version: "2.335.0" },
  );
  assert.equal(result.status, "deprecated");
  assert.equal(result.overrideCooldown, true);
  assert.equal(result.driftEntry.dependency, "actions-runner-deprecation");
  assert.equal(result.driftEntry.critical, true);
  assert.equal(result.driftEntry.hardFail, true);
  assert.equal(result.driftEntry.ageDays, 10);
});

test("transient 5xx, rate-limit, and permission errors degrade gracefully while 404 fails closed", () => {
  for (const [statusName, message, headers, expectedPattern] of [
    ["ServiceUnavailable", "503 Service Unavailable", {}, /503/u],
    [
      "TooManyRequests",
      "429 Too Many Requests",
      { "Retry-After": "30" },
      /429/u,
    ],
    [
      "Forbidden",
      "API rate limit exceeded",
      { "X-RateLimit-Remaining": "0" },
      /403/u,
    ],
    [
      "Forbidden",
      "Resource not accessible by integration",
      {},
      /administration:read/u,
    ],
    ["Unauthorized", "Bad credentials", {}, /401.*administration:read/u],
  ]) {
    const run = invokeWithHttpError(statusName, message, headers);
    assert.equal(run.status, 0, run.stderr + run.stdout);
    const parsed = JSON.parse(run.stdout);
    assert.equal(parsed.available, false);
    assert.equal(parsed.status, "unavailable");
    assert.equal(parsed.overrideCooldown, false);
    assert.equal(parsed.driftEntry, null);
    assert.match(parsed.diagnostic, expectedPattern);
  }

  const notFound = invokeWithHttpError("NotFound", "404 Not Found");
  assert.notEqual(notFound.status, 0);
  assert.match(notFound.stderr + notFound.stdout, /404/u);
});

test("freshness monitor wires runner deprecation check with 2026-03-10 API version and cooldown override", () => {
  const source = readFileSync(freshnessScript, "utf8");
  assert.match(source, /'X-GitHub-Api-Version'\s*=\s*'2026-03-10'/u);
  assert.match(source, /RunnerDeprecation\.ps1/u);
  assert.match(source, /Get-RunnerVersionDeprecation/u);
  assert.match(source, /Resolve-RunnerDeprecationStatus/u);
  assert.match(source, /\$runnerDeprecation\.overrideCooldown/u);
  assert.match(source, /\$drift\.Add\(\$runnerDeprecation\.driftEntry\)/u);
});
