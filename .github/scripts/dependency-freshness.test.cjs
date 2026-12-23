"use strict";

const assert = require("node:assert/strict");
const { mkdtempSync, readFileSync, rmSync } = require("node:fs");
const { tmpdir } = require("node:os");
const { join, resolve } = require("node:path");
const { spawnSync } = require("node:child_process");
const test = require("node:test");

const repoRoot = resolve(__dirname, "..", "..");
const pins = JSON.parse(readFileSync(join(repoRoot, "release", "dependencies.json"), "utf8"));
const [, runnerImage, runnerVersion] =
  /^FROM (ghcr\.io\/actions\/actions-runner:([0-9.]+))@/mu.exec(
    readFileSync(join(repoRoot, "Dockerfile"), "utf8"),
  );

const harness = String.raw`
$ErrorActionPreference = 'Stop'
. (Join-Path $env:REPO_ROOT 'scripts/ReleasePinSources.ps1')
$pins = Get-Content -Raw (Join-Path $env:REPO_ROOT 'release/dependencies.json') | ConvertFrom-Json
$runner = Get-RunnerBasePin (Join-Path $env:REPO_ROOT 'Dockerfile')
$versions = @{
    'actions/runner' = $runner.version
    'actions/scaleset' = $pins.scaleSetClient.version
    'docker/buildx' = $pins.buildx.version
    'moby/buildkit' = $pins.buildKit.version
    'docker/buildkit-syft-scanner' = $pins.buildKitSbomScanner.version
    'anchore/syft' = $pins.syft.version
    'PowerShell/PowerShell' = $pins.powerShell.version
    'cli/cli' = $pins.gh.version
    'astral-sh/uv' = $pins.uv.version
}
$commits = @{ 'actions/scaleset' = $pins.scaleSetClient.commit }
foreach ($action in Get-WorkflowActionPin (Join-Path $env:REPO_ROOT '.github/workflows')) {
    $versions[$action.repository] = $action.version
    $commits[$action.repository] = $action.commit
}
$runnerSha = 'd' * 64
$assets = @{
    'actions/runner' = "actions-runner-linux-x64-$($runner.version).tar.gz", $runnerSha
    'docker/buildx' = "buildx-v$($pins.buildx.version).linux-amd64", $pins.buildx.linuxAmd64Sha256
    'PowerShell/PowerShell' = "powershell-$($pins.powerShell.version)-linux-x64.tar.gz", $pins.powerShell.linuxX64ArchiveSha256
    'cli/cli' = "gh_$($pins.gh.version)_linux_amd64.tar.gz", $pins.gh.linuxAmd64ArchiveSha256
    'astral-sh/uv' = 'uv-x86_64-unknown-linux-gnu.tar.gz', $pins.uv.linuxX64ArchiveSha256
}
$digests = @{
    $runner.image = $runner.digest
    $pins.buildKit.image = $pins.buildKit.digest
    $pins.buildKitSbomScanner.image = $pins.buildKitSbomScanner.digest
    $pins.syft.image = $pins.syft.digest
}
$platformDigests = @{
    $pins.buildKit.image = $pins.buildKit.linuxAmd64Digest
    $pins.buildKitSbomScanner.image = $pins.buildKitSbomScanner.linuxAmd64Digest
}

function Get-Versions([string] $Version) {
    $Version
    if ($scenario['drift']) {
        $parsed = [version]$Version
        "$($parsed.Major + 2).0.0"
        "$($parsed.Major + 1).0.0"
    }
}

function Get-Date2026([string] $Version, [string] $Pinned) {
    "2026-0$(1 + ([version]$Version).Major - ([version]$Pinned).Major)-01T00:00:00Z"
}

function Invoke-RestMethod($Headers, $Uri) {
    switch -Regex ($Uri) {
        '/deprecations/' {
            return [pscustomobject]@{ registration_deprecates_at = $null; runtime_deprecates_at = $null }
        }
        'runner-images/commits' { return , @([pscustomobject]@{ sha = 'e' * 40 }) }
        'raw\.githubusercontent\.com' {
            return "- PowerShell $(@(Get-Versions $pins.powerShell.version)[-1])" + [char]10 +
                "- GitHub CLI $(@(Get-Versions $pins.gh.version)[-1])" + [char]10
        }
        '/@v/v(.+)\.info$' {
            return [pscustomobject]@{ Time = Get-Date2026 $Matches[1] $pins.govulncheck.version }
        }
        'nodejs\.org' {
            return Get-Versions $pins.node.version | ForEach-Object {
                [pscustomobject]@{ version = "v$_"; lts = 'LTS'; date = (Get-Date2026 $_ $pins.node.version).Substring(0, 10) }
            }
        }
        'go\.dev' {
            return Get-Versions $pins.go.version | Sort-Object { [version]$_ } -Descending | ForEach-Object {
                [pscustomobject]@{ version = "go$_"; stable = $true; files = @([pscustomobject]@{
                    os = 'linux'; arch = 'amd64'; kind = 'archive'; filename = "go$_.tar.gz"; sha256 = $pins.go.linuxAmd64ArchiveSha256
                }) }
            }
        }
        'golang/go/tags' { return Get-Versions $pins.go.version | ForEach-Object { [pscustomobject]@{ name = "go$_" } } }
        'golang/go/commits/go(.+)$' {
            return [pscustomobject]@{ commit = @{ committer = @{ date = Get-Date2026 $Matches[1] $pins.go.version } } }
        }
        '/repos/([^/]+/[^/]+)/git/ref/tags/' {
            return [pscustomobject]@{ object = [pscustomobject]@{ type = 'commit'; sha = $commits[$Matches[1]] } }
        }
        '/repos/([^/]+/[^/]+)/releases/tags/v(.+)$' {
            return [pscustomobject]@{ published_at = Get-Date2026 $Matches[2] $versions[$Matches[1]] }
        }
        '/repos/([^/]+/[^/]+)/releases\?' {
            $repository = $Matches[1]
            $asset = $assets[$repository]
            $digest = if ($asset -and $scenario['unchecksummed'] -ne $repository) { "sha256:$($asset[1])" } else { '' }
            return Get-Versions $versions[$repository] | ForEach-Object {
                [pscustomobject]@{
                    tag_name = "v$_"
                    draft = $false
                    prerelease = $false
                    published_at = Get-Date2026 $_ $versions[$repository]
                    html_url = "https://github.com/$repository/releases/tag/v$_"
                    body = "<!-- BEGIN SHA linux-x64 -->$runnerSha<!-- END SHA linux-x64 -->"
                    assets = @(if ($asset) {
                        [pscustomobject]@{ name = $asset[0]; digest = $digest; browser_download_url = "https://example.invalid/$($asset[0])" }
                    })
                }
            }
        }
    }
    throw "unexpected request: $Uri"
}

function Invoke-WebRequest($Uri) {
    [pscustomobject]@{ Content = @(Get-Versions $pins.govulncheck.version | ForEach-Object { "v$_" }) -join [char]10 }
}

function docker {
    $reference = $args[3]
    $global:LASTEXITCODE = 0
    if ($scenario['uninspectable'] -eq $reference) {
        $global:LASTEXITCODE = 1
        return 'denied'
    }
    if ($args -contains '--raw') {
        return @{ manifests = @(@{ digest = $platformDigests[$reference]; platform = @{ os = 'linux'; architecture = 'amd64' } }) } |
            ConvertTo-Json -Depth 4
    }
    if ($scenario['undigested'] -eq $reference) {
        return "Name: $reference"
    }
    "Name: $reference"
    "Digest: $($digests[$reference])"
}

$results = foreach ($scenario in $env:SCENARIOS | ConvertFrom-Json -AsHashtable) {
    try {
        $null = & (Join-Path $env:REPO_ROOT 'scripts/Test-DependencyFreshness.ps1') -OutputPath $env:REPORT_PATH
        Get-Content -Raw $env:REPORT_PATH | ConvertFrom-Json -AsHashtable -DateKind String
    } catch {
        $_.Exception.Message
    }
}
ConvertTo-Json -InputObject @($results) -Depth 8 -Compress
`;

function runScenarios(scenarios) {
  const directory = mkdtempSync(join(tmpdir(), "dependency-freshness-"));
  try {
    const result = spawnSync("pwsh", ["-NoProfile", "-NonInteractive", "-Command", harness], {
      encoding: "utf8",
      env: {
        ...process.env,
        REPO_ROOT: repoRoot,
        REPORT_PATH: join(directory, "report.json"),
        SCENARIOS: JSON.stringify(scenarios),
      },
    });
    assert.equal(result.status, 0, result.stderr + result.stdout);
    return JSON.parse(result.stdout);
  } finally {
    rmSync(directory, { recursive: true, force: true });
  }
}

test("matching pins report no drift", () => {
  const [report] = runScenarios([{}]);
  assert.deepEqual(report.drift, []);
  assert.equal(report.hardFail, false);
});

test("the drift clock of every dependency starts at its first unadopted release", () => {
  const [report] = runScenarios([{ drift: true }]);
  const next = (version, step) => `${Number(version.split(".")[0]) + step}.0.0`;
  const expected = [
    ["actions-runner", runnerVersion, 2],
    ["actions-scaleset", pins.scaleSetClient.version, 2],
    ["docker-buildx", pins.buildx.version, 2],
    ["moby-buildkit", pins.buildKit.version, 2],
    ["buildkit-syft-scanner", pins.buildKitSbomScanner.version, 2],
    ["syft", pins.syft.version, 2],
    ["govulncheck", pins.govulncheck.version, 2],
    ["github-hosted-powershell", pins.powerShell.version, 1],
    ["github-hosted-gh", pins.gh.version, 1],
    ["node-lts", pins.node.version, 2],
    ["go", pins.go.version, 2],
    ["uv", pins.uv.version, 2],
  ].map(([dependency, pinned, step]) => ({
    dependency,
    pinned,
    latest: next(pinned, step),
    publishedAt: "2026-02-01",
  }));
  const observed = report.drift.map((entry) => ({
    dependency: entry.dependency,
    pinned: entry.pinned,
    latest: entry.latest,
    publishedAt: entry.publishedAt.slice(0, 10),
  }));
  const isAction = (entry) => entry.dependency.startsWith("github-action:");
  assert.deepEqual(
    observed.filter((entry) => !isAction(entry)),
    expected,
  );
  assert.deepEqual(
    [...new Set(observed.filter(isAction).map((entry) => entry.publishedAt))],
    ["2026-02-01"],
  );
});

test("a release asset without a SHA-256 digest fails closed for every archive", () => {
  assert.deepEqual(
    runScenarios([
      { unchecksummed: "actions/runner" },
      { unchecksummed: "docker/buildx" },
      { unchecksummed: "PowerShell/PowerShell" },
      { unchecksummed: "cli/cli" },
      { unchecksummed: "astral-sh/uv" },
    ]),
    [
      `Official runner release is missing a checksummed actions-runner-linux-x64-${runnerVersion}.tar.gz asset`,
      `Official Buildx release is missing a checksummed buildx-v${pins.buildx.version}.linux-amd64 asset`,
      `Official PowerShell release is missing a checksummed powershell-${pins.powerShell.version}-linux-x64.tar.gz asset`,
      `Official GitHub CLI release is missing a checksummed gh_${pins.gh.version}_linux_amd64.tar.gz asset`,
      "Official uv release is missing a checksummed uv-x86_64-unknown-linux-gnu.tar.gz asset",
    ],
  );
});

test("an image that cannot be inspected or has no index digest fails closed", () => {
  assert.deepEqual(
    runScenarios([
      { uninspectable: pins.buildKit.image },
      { uninspectable: pins.syft.image },
      { uninspectable: runnerImage },
      { undigested: pins.buildKit.image },
      { undigested: pins.syft.image },
      { undigested: runnerImage },
    ]),
    [
      `Unable to inspect official image ${pins.buildKit.image}: denied`,
      `Unable to inspect official Syft image ${pins.syft.image}: denied`,
      `Unable to inspect official runner image ${runnerImage}: denied`,
      `Official image inspection did not return an index digest: ${pins.buildKit.image}`,
      `Official Syft image inspection did not return an index digest: ${pins.syft.image}`,
      `Official runner image inspection did not return an index digest: ${runnerImage}`,
    ],
  );
});
