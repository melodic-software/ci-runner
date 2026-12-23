[CmdletBinding()]
param(
    [string] $RepositoryRoot = (Split-Path -Parent $PSScriptRoot)
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$dependencies = Get-Content -Raw -LiteralPath (Join-Path $RepositoryRoot 'release\dependencies.json') | ConvertFrom-Json
. (Join-Path $PSScriptRoot 'ReleasePinSources.ps1')

function Assert-ContainsAll {
    param(
        $Text,
        [string] $Message,
        [string[]] $Fragments
    )

    foreach ($fragment in $Fragments) {
        if (-not $Text.Contains($fragment)) {
            throw "$Message$fragment"
        }
    }
}

foreach ($retired in @('runner', 'githubActions', 'zizmor', 'actionlint')) {
    if ($dependencies.PSObject.Properties.Name -contains $retired) {
        throw (
            "release/dependencies.json must not record $retired; " +
            'runner and githubActions are read from Dockerfile and workflow uses: lines ' +
            '(scripts/ReleasePinSources.ps1), and zizmor/actionlint are pinned in ' +
            'melodic-software/ci-workflows .github/actions/{zizmor,actionlint}/action.yml')
    }
}
$dockerfile = Get-Content -Raw -LiteralPath (Join-Path $RepositoryRoot 'Dockerfile')
$freshnessMonitor = Get-Content -Raw -LiteralPath (Join-Path $RepositoryRoot 'scripts\Test-DependencyFreshness.ps1')

Assert-ContainsAll -Text $freshnessMonitor -Message (
    'Dependency freshness monitor is missing a fail-closed integrity/aging contract: ') -Fragments @(
    'Get-FirstUnadoptedReleaseDate',
    'Get-ReleaseForVersion',
    'Get-RunnerAdoptionCandidate',
    'Get-RunnerVersionDeprecation',
    'Resolve-RunnerDeprecationStatus',
    'Get-LatestRelease $runnerCandidates.eligible',
    'repository-pin-ancestry:',
    'compare/$($repositoryPin.commit)...$($latest.sha)?per_page=1&page=1',
    '$pinnedRunnerRelease',
    '$pinnedScaleSetRelease',
    '$pinnedActionRelease',
    '$runnerBase.image',
    '<!-- BEGIN SHA linux-x64 -->',
    'Get-WorkflowActionPin',
    '$dependencies.syft.image'
)

foreach ($dependency in @($dependencies.buildx, $dependencies.buildKit, $dependencies.buildKitSbomScanner)) {
    if ($dependency.version -notmatch '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' -or
        $dependency.source -notmatch '^https://github\.com/') {
        throw "Invalid reviewed Docker builder dependency: $($dependency | ConvertTo-Json -Compress)"
    }
}
if ($dependencies.buildx.linuxAmd64Sha256 -notmatch '^[0-9a-f]{64}$') {
    throw 'Buildx linux/amd64 asset must have an exact lowercase SHA-256 pin'
}
foreach ($dependency in @($dependencies.buildKit, $dependencies.buildKitSbomScanner)) {
    if ($dependency.digest -notmatch '^sha256:[0-9a-f]{64}$' -or
        $dependency.linuxAmd64Digest -notmatch '^sha256:[0-9a-f]{64}$') {
        throw "Builder image dependency must pin index and linux/amd64 digests: $($dependency.image)"
    }
}

$null = Get-RunnerBasePin (Join-Path $RepositoryRoot 'Dockerfile')

$dockerfilePins = @(
    "ARG POWERSHELL_VERSION=$($dependencies.powerShell.version)",
    "ARG POWERSHELL_SHA256=$($dependencies.powerShell.linuxX64ArchiveSha256)",
    "ARG GH_VERSION=$($dependencies.gh.version)",
    "ARG GH_SHA256=$($dependencies.gh.linuxAmd64ArchiveSha256)",
    "ARG NODE_VERSION=$($dependencies.node.version)",
    "ARG NODE_SHA256=$($dependencies.node.linuxX64ArchiveSha256)",
    "ARG GO_VERSION=$($dependencies.go.version)",
    "ARG GO_SHA256=$($dependencies.go.linuxAmd64ArchiveSha256)",
    "ARG UV_VERSION=$($dependencies.uv.version)",
    "ARG UV_SHA256=$($dependencies.uv.linuxX64ArchiveSha256)"
)
if ($dependencies.node.linuxX64ArchiveSha256 -notmatch '^[0-9a-f]{64}$') {
    throw 'Node.js linux-x64 archive must have an exact lowercase SHA-256 pin'
}
if ($dependencies.go.linuxAmd64ArchiveSha256 -notmatch '^[0-9a-f]{64}$') {
    throw 'Go linux-amd64 archive must have an exact lowercase SHA-256 pin'
}
if ($dependencies.uv.linuxX64ArchiveSha256 -notmatch '^[0-9a-f]{64}$') {
    throw 'uv linux-x64 archive must have an exact lowercase SHA-256 pin'
}
Assert-ContainsAll -Text $dockerfile -Fragments $dockerfilePins -Message (
    'Dockerfile dependency pin disagrees with release/dependencies.json: ')

$workerVerifier = Get-Content -Raw -LiteralPath (Join-Path $RepositoryRoot 'scripts\verify-worker-image.sh')
$rootlessDotnetContract = @(
    'install --directory --owner=runner --group=runner --mode=0755',
    'DOTNET_INSTALL_DIR=/home/runner/.dotnet',
    'DOTNET_ROOT=/home/runner/.dotnet',
    'NUGET_PACKAGES=/home/runner/.nuget/packages',
    'PATH=/home/runner/.dotnet:/home/runner/.dotnet/tools:${PATH}'
)
Assert-ContainsAll -Text $dockerfile -Fragments $rootlessDotnetContract -Message (
    'Dockerfile is missing the rootless .NET worker contract: ')
Assert-ContainsAll -Text $workerVerifier -Message (
    'Worker image verifier is missing the rootless .NET/toolcache contract: ') -Fragments @(
    'image_env DOTNET_INSTALL_DIR',
    'image_env DOTNET_ROOT',
    'image_env NUGET_PACKAGES',
    'RUNNER_TOOL_CACHE RUNNER_TOOLSDIRECTORY AGENT_TOOLSDIRECTORY'
)
if ($dockerfile -match '(?m)^\s*(?:ENV\s+)?(?:RUNNER_TOOL_CACHE|RUNNER_TOOLSDIRECTORY|AGENT_TOOLSDIRECTORY)=') {
    throw 'Dockerfile must leave runner toolcache selection to the official runner process'
}

$goModPath = Join-Path $RepositoryRoot 'go.mod'
if (Test-Path -LiteralPath $goModPath) {
    $goMod = Get-Content -Raw -LiteralPath $goModPath
    $scaleSetPattern = (
        [regex]::Escape('github.com/actions/scaleset') + '\s+v' +
        [regex]::Escape($dependencies.scaleSetClient.version))
    if ($goMod -notmatch $scaleSetPattern) {
        throw "go.mod must pin github.com/actions/scaleset v$($dependencies.scaleSetClient.version)"
    }
    $goDirectivePattern = '(?m)^go\s+' + [regex]::Escape($dependencies.go.version) + '$'
    if ($goMod -notmatch $goDirectivePattern) {
        throw "go.mod must pin the Go directive to $($dependencies.go.version)"
    }
}

$workflowFiles = Get-ChildItem -LiteralPath (Join-Path $RepositoryRoot '.github\workflows') -Filter '*.yml' -File
$workflowText = ($workflowFiles | ForEach-Object { Get-Content -Raw -LiteralPath $_.FullName }) -join "`n"
$existingReleaseVerifier = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot '.github\scripts\verify-existing-release.sh')
$workerCandidateVerifier = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot '.github\scripts\release-verify-worker-candidate.sh')
$windowsArchiveBuilder = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot '.github\scripts\release-build-windows-archive.sh')
$publishedReleaseProver = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot '.github\scripts\release-prove-published.sh')
$imagePromoter = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot '.github\scripts\release-promote-image.sh')
$releaseScriptsText = @(
    $existingReleaseVerifier,
    $workerCandidateVerifier,
    $windowsArchiveBuilder,
    $publishedReleaseProver,
    $imagePromoter
) -join "`n"
$buildxInstaller = Get-Content -Raw -LiteralPath (Join-Path $RepositoryRoot 'scripts\install-verified-buildx.sh')
$requiredInstallerFragments = @(
    '.buildx.version',
    '.buildx.linuxAmd64Sha256',
    'sha256sum --check --strict',
    'docker buildx version',
    'https://github.com/docker/buildx/releases/download/'
)
Assert-ContainsAll -Text $buildxInstaller -Fragments $requiredInstallerFragments -Message (
    'Verified Buildx installer is missing required behavior: ')

$buildKitReference = "$($dependencies.buildKit.image)@$($dependencies.buildKit.digest)"
$scannerReference = "$($dependencies.buildKitSbomScanner.image)@$($dependencies.buildKitSbomScanner.digest)"
$compatibilityGenerator = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot 'scripts\New-CompatibilityManifest.ps1')
$compatibilityFields = @(
    'buildxVersion',
    'buildxLinuxAmd64Sha256',
    'buildKitVersion',
    'buildKitDigest',
    'buildKitLinuxAmd64Digest',
    'sbomGeneratorVersion',
    'sbomGeneratorDigest',
    'sbomGeneratorLinuxAmd64Digest'
)
foreach ($field in $compatibilityFields) {
    if (-not $compatibilityGenerator.Contains("$field =")) {
        throw "Compatibility manifest generator does not bind reviewed builder evidence: $field"
    }
}
Assert-ContainsAll -Text $workflowText -Message 'Workflow release contract is missing: ' -Fragments @(
    "image=$buildKitReference",
    "sbom: generator=$scannerReference",
    "SCANNER_MANIFEST_DIGEST: $($dependencies.buildKitSbomScanner.digest)",
    'cache-binary: false',
    'buildkitd-flags: --debug=false',
    'queue: max',
    'release validate --manifest',
    'run: bash .github/scripts/verify-existing-release.sh',
    'run: bash .github/scripts/release-verify-worker-candidate.sh',
    'run: bash .github/scripts/release-build-windows-archive.sh',
    'run: bash .github/scripts/release-prove-published.sh',
    'run: bash .github/scripts/release-promote-image.sh',
    'release-transaction.cjs reconcile',
    'uses: melodic-software/ci-workflows/.github/actions/actionlint@main',
    'uses: melodic-software/ci-workflows/.github/actions/zizmor@main',
    '"persona":"pedantic"'
)
Assert-ContainsAll -Text $workerCandidateVerifier -Message 'Worker candidate verifier is missing: ' -Fragments @(
    '.buildDefinition.resolvedDependencies | type == "array"',
    '.buildDefinition.resolvedDependencies[]?',
    'https://github.com/moby/buildkit/blob/master/docs/attestations/slsa-definitions.md'
)
if (-not $windowsArchiveBuilder.Contains('CONTENTS.sha256')) {
    throw 'Windows archive builder is missing: CONTENTS.sha256'
}
Assert-ContainsAll -Text $publishedReleaseProver -Message 'Published release prover is missing: ' -Fragments @(
    'gh release verify ',
    'gh release verify-asset '
)
Assert-ContainsAll -Text $existingReleaseVerifier -Message 'Existing release verifier is missing: ' -Fragments @(
    'gh release view "$RELEASE_VERSION" --repo "$GITHUB_REPOSITORY" --json assets'
)
if ($workflowText -match '(?m)^\s*sbom:\s*true\s*$' -or
    $workflowText -match '(?i)buildkit-syft-scanner:(?:stable|latest)' -or
    $workflowText -match '(?i)moby/buildkit:(?:buildx-stable|latest|master)') {
    throw 'Workflow contains a mutable BuildKit or SBOM generator configuration'
}
if ($workflowText.Contains('SCANNER_AMD64_DIGEST') -or
    $workflowText.Contains('.materials[]?') -or
    $releaseScriptsText.Contains('SCANNER_AMD64_DIGEST') -or
    $releaseScriptsText.Contains('.materials[]?')) {
    throw 'Workflow still validates obsolete pre-SLSA-v1 provenance fields'
}
$setupBuildxPattern = (
    '(?ms)^\s{8}uses:\s*docker/setup-buildx-action@[0-9a-f]{40}[^\r\n]*\r?\n' +
    '(?<block>.*?)(?=^\s{6}- name:|^\s{2}[A-Za-z0-9_-]+:|\z)')
$setupBuildxMatches = [regex]::Matches($workflowText, $setupBuildxPattern)
if ($setupBuildxMatches.Count -eq 0) {
    throw 'No pinned setup-buildx action block was found'
}
foreach ($match in $setupBuildxMatches) {
    $block = $match.Groups['block'].Value
    Assert-ContainsAll -Text $block -Message (
        'Every setup-buildx block must use the reviewed verified-builder contract: missing ') -Fragments @(
        'cache-binary: false',
        "image=$buildKitReference",
        'buildkitd-flags: --debug=false'
    )
    if ($block -match '(?m)^\s*version:') {
        throw 'setup-buildx must not download or execute a version before checksum verification'
    }
}
$releaseWorkflow = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot '.github\workflows\release-publish-image.yml')
$releaseTransaction = Get-Content -Raw -LiteralPath (
    Join-Path $RepositoryRoot '.github\scripts\release-transaction.cjs')
$publishEvidenceMatch = [regex]::Match(
    $releaseWorkflow,
    '(?ms)^  publish-evidence:\s*\r?\n(?<block>.*?)(?=^  [A-Za-z0-9_-]+:\s*\r?\n|\z)')
if (-not $publishEvidenceMatch.Success) {
    throw 'Release workflow is missing the publish-evidence job'
}
$publishEvidenceBlock = $publishEvidenceMatch.Groups['block'].Value
$artifactMetadataPermissions = [regex]::Matches(
    $releaseWorkflow,
    '(?m)^\s+artifact-metadata:\s*write(?:\s*#.*)?$')
if ($artifactMetadataPermissions.Count -ne 1 -or
    $publishEvidenceBlock -notmatch '(?m)^      artifact-metadata:\s*write(?:\s*#.*)?$') {
    throw 'artifact-metadata:write must exist exactly once and only in publish-evidence'
}

$workerAttestationMatch = [regex]::Match(
    $releaseWorkflow,
    '(?ms)^      - name: Attest worker image\r?\n(?<block>.*?)(?=^      - name:|\z)')
if (-not $workerAttestationMatch.Success) {
    throw 'Release workflow is missing the worker attestation step'
}
$workerAttestationBlock = $workerAttestationMatch.Groups['block'].Value
Assert-ContainsAll -Text $workerAttestationBlock -Message (
    'Worker attestation must explicitly request an artifact storage record: ') -Fragments @(
    'id: worker-attestation',
    'push-to-registry: true',
    'create-storage-record: true'
)

$storageRecordCheckMatch = [regex]::Match(
    $releaseWorkflow,
    '(?ms)^      - name: Require worker artifact storage record\r?\n(?<block>.*?)(?=^      - name:|\z)')
if (-not $storageRecordCheckMatch.Success) {
    throw 'Release workflow is missing the worker storage-record fail-closed check'
}
$storageRecordCheckBlock = $storageRecordCheckMatch.Groups['block'].Value
Assert-ContainsAll -Text $storageRecordCheckBlock -Message (
    'Worker storage-record check is missing required fail-closed behavior: ') -Fragments @(
    "if: `${{ steps.release.outputs.exists != 'true' }}",
    'STORAGE_RECORD_IDS: ${{ steps.worker-attestation.outputs.storage-record-ids }}',
    '[[ "$STORAGE_RECORD_IDS" =~ ^[0-9]+(,[0-9]+)*$ ]]'
)
if ([regex]::Matches($releaseWorkflow, '(?m)^\s+create-storage-record:\s*true\s*$').Count -ne 1) {
    throw 'Only the worker attestation may request an artifact storage record'
}
Assert-ContainsAll -Text $releaseTransaction -Message (
    'Resumable release transaction is missing a fail-closed contract: ') -Fragments @(
    'transactionMarker(sourceSHA)',
    'more than one release exists for the requested tag',
    'await api.deleteAsset(actual.id)',
    'await assertRemoteTag(api, input)',
    'make_latest: input.prerelease ? "false" : "legacy"'
)
$candidateIndex = $releaseWorkflow.IndexOf('Build and push untagged worker candidate', [StringComparison]::Ordinal)
$workerAttestationIndex = $releaseWorkflow.IndexOf('Attest worker image', [StringComparison]::Ordinal)
$storageRecordCheckIndex = $releaseWorkflow.IndexOf(
    'Require worker artifact storage record',
    [StringComparison]::Ordinal)
$uploadIndex = $releaseWorkflow.IndexOf('Upload immutable release evidence', [StringComparison]::Ordinal)
$publishIndex = $releaseWorkflow.IndexOf('Publish GitHub release before OCI tag promotion', [StringComparison]::Ordinal)
$promoteIndex = $releaseWorkflow.IndexOf('promote-image:', [StringComparison]::Ordinal)
$promoteScriptIndex = $releaseWorkflow.IndexOf(
    'run: bash .github/scripts/release-promote-image.sh',
    [StringComparison]::Ordinal)
if ($candidateIndex -lt 0 -or
    $workerAttestationIndex -le $candidateIndex -or
    $storageRecordCheckIndex -le $workerAttestationIndex -or
    $uploadIndex -le $storageRecordCheckIndex -or
    $publishIndex -le $uploadIndex -or
    $promoteIndex -le $publishIndex) {
    throw (
        'Untagged worker attestation and storage-record verification ' +
        'must precede release publication and OCI promotion')
}
if (-not $releaseWorkflow.Contains('push-by-digest=true') -or
    $releaseWorkflow.Contains('docker buildx imagetools create') -or
    $promoteScriptIndex -le $promoteIndex -or
    -not $imagePromoter.Contains('docker buildx imagetools create')) {
    throw 'Worker publication must build by digest and promote tags only in the final promotion job'
}
$reusablePins = @{}
foreach ($workflow in $dependencies.reusableWorkflows) {
    if ($workflow.reference -notmatch '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/\.github/workflows/[A-Za-z0-9_.-]+\.ya?ml$' -or
        $workflow.commit -notmatch '^[0-9a-f]{40}$' -or
        $workflow.source -ne ('https://github.com/' +
            $workflow.reference.Replace('/.github/workflows/', "/blob/$($workflow.commit)/.github/workflows/"))) {
        throw "Invalid reusable-workflow dependency manifest entry: $($workflow | ConvertTo-Json -Compress)"
    }
    if ($reusablePins.ContainsKey($workflow.reference)) {
        throw "Duplicate reusable-workflow dependency manifest entry: $($workflow.reference)"
    }
    $reusablePins[$workflow.reference] = $workflow
}
$repositoryPins = @{}
foreach ($pin in $dependencies.repositoryPins) {
    if ($pin.repository -notmatch '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$' -or
        $pin.commit -notmatch '^[0-9a-f]{40}$' -or
        $pin.source -ne "https://github.com/$($pin.repository)/tree/$($pin.commit)") {
        throw "Invalid repository-wide dependency pin: $($pin | ConvertTo-Json -Compress)"
    }
    if ($repositoryPins.ContainsKey($pin.repository)) {
        throw "Duplicate repository-wide dependency pin: $($pin.repository)"
    }
    $repositoryPins[$pin.repository] = $pin
}
$observedReusableWorkflows = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
$observedRepositoryPins = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
$toolPins = @{
    govulncheck = "golang.org/x/vuln/cmd/govulncheck@v$($dependencies.govulncheck.version)"
    syft = "$($dependencies.syft.image)@$($dependencies.syft.digest)"
    node = "node-version: $($dependencies.node.version)"
    buildVersion = 'github.com/melodic-software/ci-runner/internal/buildinfo.Version'
}
foreach ($tool in $toolPins.GetEnumerator()) {
    if (-not $workflowText.Contains($tool.Value)) {
        throw "Workflow $($tool.Key) pin disagrees with release/dependencies.json: $($tool.Value)"
    }
}

foreach ($workflow in $workflowFiles) {
    $content = Get-Content -Raw -LiteralPath $workflow.FullName
    foreach ($match in [regex]::Matches($content, '(?m)^\s*uses:\s*(?<reference>[^\s#]+)')) {
        $reference = $match.Groups['reference'].Value
        if ($reference.StartsWith('./')) {
            continue
        }
        if (Test-UnpinnedOwner $reference) {
            continue
        }
        if ($reference -notmatch '@[0-9a-f]{40}$') {
            throw (
                "$($workflow.Name) contains an action or reusable workflow " +
                "that is not pinned to a full commit SHA: $reference")
        }
        $parts = $reference -split '@', 2
        if ($reusablePins.ContainsKey($parts[0])) {
            if ($reusablePins[$parts[0]].commit -ne $parts[1]) {
                throw "$($workflow.Name) pin for $($parts[0]) disagrees with release/dependencies.json: $($parts[1])"
            }
            $observedReusableWorkflows.Add($parts[0]) | Out-Null
            continue
        }
        $repositoryPin = $repositoryPins.GetEnumerator() | Where-Object {
            $parts[0] -eq $_.Key -or $parts[0].StartsWith("$($_.Key)/", [StringComparison]::OrdinalIgnoreCase)
        } | Select-Object -First 1
        if ($repositoryPin) {
            if ($repositoryPin.Value.commit -ne $parts[1]) {
                throw (
                    "$($workflow.Name) pin for $($parts[0]) disagrees with " +
                    "repository pin $($repositoryPin.Key): $($parts[1])")
            }
            $observedRepositoryPins.Add($repositoryPin.Key) | Out-Null
            continue
        }
    }
    if ($content -match '(?m)^\s*runs-on:\s*ubuntu-latest\s*$') {
        throw "$($workflow.Name) uses the moving ubuntu-latest label"
    }
    if ($content -match '(?m)^\s*secrets:\s*inherit\s*$') {
        throw "$($workflow.Name) uses forbidden implicit secret inheritance"
    }
}

$pinnedElsewhere = @($repositoryPins.Keys) + @($reusablePins.Keys | ForEach-Object { ($_ -split '/')[0..1] -join '/' })
$null = Get-WorkflowActionPin (Join-Path $RepositoryRoot '.github\workflows') $pinnedElsewhere
foreach ($reference in $reusablePins.Keys) {
    if (-not $observedReusableWorkflows.Contains($reference)) {
        throw "Stale reusable-workflow dependency manifest entry is not used by a workflow: $reference"
    }
}
foreach ($repository in $repositoryPins.Keys) {
    if (-not $observedRepositoryPins.Contains($repository)) {
        throw "Stale repository-wide dependency pin is not used by a workflow: $repository"
    }
}

Write-Output 'Release and workflow pins are internally consistent.'
