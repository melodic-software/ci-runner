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
const apiVersion = "2026-03-10";
const apiToken = "test-token-value";

function deprecationUrl(version) {
  return `https://api.github.com/repos/melodic-software/ci-runner/actions/runners/deprecations/${version}`;
}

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

function runDeprecationStatus(mockBody, options = {}) {
  const version = options.version ?? "2.338.0";
  const command = [
    "Set-StrictMode -Version Latest",
    "$ErrorActionPreference = 'Stop'",
    ". $env:DEPRECATION_SCRIPT",
    "function Invoke-RestMethod {",
    "  param($Headers, $Uri)",
    "  if ($Uri -cne $env:EXPECTED_URI -or $Headers['X-GitHub-Api-Version'] -cne $env:API_VERSION) {",
    "    throw \"unexpected request: $Uri with API version $($Headers['X-GitHub-Api-Version'])\"",
    "  }",
    ...mockBody,
    "}",
    "$headers = @{ Authorization = \"Bearer $env:API_TOKEN\"; 'X-GitHub-Api-Version' = $env:API_VERSION }",
    "$raw = Get-RunnerVersionDeprecation -Repository 'melodic-software/ci-runner' -Version $env:TEST_VERSION -Headers $headers",
    "$status = Resolve-RunnerDeprecationStatus -Deprecation $raw -PinnedVersion $env:TEST_VERSION -Now ([DateTimeOffset]::Parse($env:NOW_ISO)) -LeadDays ([int]$env:LEAD_DAYS)",
    "$status | ConvertTo-Json -Depth 6 -Compress",
  ].join("\n");
  return runPwsh(command, {
    TEST_VERSION: version,
    EXPECTED_URI: deprecationUrl(version),
    API_VERSION: apiVersion,
    API_TOKEN: apiToken,
    LEAD_DAYS: String(options.leadDays ?? 14),
    ...options.env,
  });
}

function parseStatus(run) {
  assert.equal(run.status, 0, run.stderr + run.stdout);
  return JSON.parse(run.stdout);
}

function invokeWithPayload(payload, options = {}) {
  return runDeprecationStatus(["  $env:MOCK_PAYLOAD | ConvertFrom-Json"], {
    ...options,
    env: { MOCK_PAYLOAD: JSON.stringify(payload) },
  });
}

function evaluatePayload(payload, options) {
  return parseStatus(invokeWithPayload(payload, options));
}

function invokeWithHttpError(statusName, message, headerPairs = {}) {
  return runDeprecationStatus(
    [
      "  $response = [System.Net.Http.HttpResponseMessage]::new([System.Net.HttpStatusCode]::$env:HTTP_STATUS)",
      "  $extra = $env:HTTP_HEADERS | ConvertFrom-Json -AsHashtable",
      "  foreach ($entry in $extra.GetEnumerator()) { $null = $response.Headers.TryAddWithoutValidation([string]$entry.Key, [string]$entry.Value) }",
      "  throw [Microsoft.PowerShell.Commands.HttpResponseException]::new($env:HTTP_MESSAGE, $response)",
    ],
    {
      version: "2.339.1",
      env: {
        HTTP_STATUS: statusName,
        HTTP_MESSAGE: message,
        HTTP_HEADERS: JSON.stringify(headerPairs),
      },
    },
  );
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
  assert.equal(result.diagnostic, null);
  assert.equal(result.earliestDeprecatesAt, null);
  assert.equal(result.daysRemaining, null);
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
  assert.equal(result.driftEntry.pinned, "2.338.0");
  assert.equal(result.driftEntry.source, deprecationUrl("2.338.0"));
  assert.equal(result.driftEntry.critical, true);
  assert.equal(result.driftEntry.hardFail, true);
  assert.equal(result.driftEntry.ageDays, 0);
});

test("runner deprecation one second beyond the lead window emits advisory notice only", () => {
  const result = evaluatePayload({
    runner_version: "2.338.0",
    registration_deprecates_at: null,
    runtime_deprecates_at: "2027-01-04T12:00:01Z",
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
  assert.equal(result.daysRemaining, -10);
  assert.equal(result.driftEntry.pinned, "2.335.0");
  assert.equal(
    result.driftEntry.latest,
    "runtime deprecated 2026-12-11T12:00:00Z",
  );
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
    const parsed = parseStatus(
      invokeWithHttpError(statusName, message, headers),
    );
    assert.equal(parsed.available, false);
    assert.equal(parsed.status, "unavailable");
    assert.equal(parsed.overrideCooldown, false);
    assert.equal(parsed.driftEntry, null);
    assert.match(parsed.diagnostic, expectedPattern);
    assert.match(parsed.diagnostic, /2\.339\.1/u);
    assert.ok(!parsed.diagnostic.includes(apiToken));
  }

  const notFound = invokeWithHttpError("NotFound", "404 Not Found");
  assert.notEqual(notFound.status, 0);
  assert.match(notFound.stderr + notFound.stdout, /404/u);
});

test("registration deprecation date alone triggers imminent critical drift", () => {
  const result = evaluatePayload({
    runner_version: "2.338.0",
    registration_deprecates_at: "2027-01-04T12:00:00Z",
    runtime_deprecates_at: null,
  });
  assert.equal(result.status, "imminent");
  assert.equal(result.overrideCooldown, true);
  assert.equal(result.daysRemaining, 14);
  assert.equal(result.driftEntry.critical, true);
  assert.equal(result.driftEntry.hardFail, true);
  assert.match(result.driftEntry.latest, /^registration deprecates /u);
});

test("earlier of the registration and runtime dates decides the status", () => {
  const sooner = "2026-12-28T12:00:00Z";
  const later = "2027-02-19T12:00:00Z";
  for (const [registration, runtime, expectedKind] of [
    [later, sooner, "runtime"],
    [sooner, later, "registration"],
  ]) {
    const result = evaluatePayload({
      runner_version: "2.338.0",
      registration_deprecates_at: registration,
      runtime_deprecates_at: runtime,
    });
    assert.equal(result.status, "imminent");
    assert.equal(result.daysRemaining, 7);
    assert.equal(
      result.driftEntry.latest,
      `${expectedKind} deprecates ${sooner}`,
    );
  }
});

test("custom lead window widens the imminent range", () => {
  const result = evaluatePayload(
    {
      runner_version: "2.338.0",
      registration_deprecates_at: null,
      runtime_deprecates_at: "2027-01-10T12:00:00Z",
    },
    { leadDays: 30 },
  );
  assert.equal(result.status, "imminent");
  assert.equal(result.leadDays, 30);
  assert.equal(result.overrideCooldown, true);
  assert.equal(result.driftEntry.critical, true);
  assert.equal(result.driftEntry.hardFail, true);
});

test("deprecation timestamp equal to now counts as deprecated", () => {
  const result = evaluatePayload({
    runner_version: "2.338.0",
    registration_deprecates_at: nowIso,
    runtime_deprecates_at: null,
  });
  assert.equal(result.status, "deprecated");
  assert.equal(result.overrideCooldown, true);
  assert.equal(result.driftEntry.critical, true);
  assert.equal(result.driftEntry.hardFail, true);
  assert.equal(result.driftEntry.ageDays, 0);
});

test("network transport failure degrades to unavailable with its cause", () => {
  const result = parseStatus(
    runDeprecationStatus([
      "  throw [System.Net.Http.HttpRequestException]::new('Connection reset by peer')",
    ]),
  );
  assert.equal(result.available, false);
  assert.equal(result.status, "unavailable");
  assert.equal(result.overrideCooldown, false);
  assert.equal(result.driftEntry, null);
  assert.match(result.diagnostic, /transport error.*Connection reset by peer/u);
});

test("malformed deprecation timestamp fails closed and names its field", () => {
  const run = invokeWithPayload({
    runner_version: "2.338.0",
    registration_deprecates_at: null,
    runtime_deprecates_at: "not-a-valid-date",
  });
  assert.notEqual(run.status, 0);
  assert.match(run.stderr + run.stdout, /unparsable runtime_deprecates_at/u);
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
