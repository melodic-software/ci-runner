[CmdletBinding()]
param(
    [string] $DependencyManifest = (Join-Path $PSScriptRoot '..\release\dependencies.json'),
    [string] $OutputPath = 'dependency-drift.json',
    [int] $HardFailAfterDays = 14,
    [int] $RunnerCooldownDays = 3,
    [int] $RunnerMajorCooldownDays = 7,
    [int] $RunnerDeprecationLeadDays = 14,
    [string] $Repository = $(
        if (-not [string]::IsNullOrWhiteSpace($env:GITHUB_REPOSITORY)) {
            $env:GITHUB_REPOSITORY
        } else {
            'melodic-software/ci-runner'
        }
    )
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$headers = @{
    Accept = 'application/vnd.github+json'
    'X-GitHub-Api-Version' = '2026-03-10'
    'User-Agent' = 'melodic-software-ci-runner-dependency-monitor'
}
if ($env:GITHUB_TOKEN) {
    $headers.Authorization = "Bearer $($env:GITHUB_TOKEN)"
}
$dependencies = Get-Content -Raw -LiteralPath $DependencyManifest | ConvertFrom-Json
. (Join-Path $PSScriptRoot 'ReleasePinSources.ps1')
. (Join-Path $PSScriptRoot 'RunnerDeprecation.ps1')
$repositoryRoot = Split-Path -Parent $PSScriptRoot
$runnerBase = Get-RunnerBasePin (Join-Path $repositoryRoot 'Dockerfile')
$pinnedElsewhere = @($dependencies.repositoryPins | ForEach-Object repository) +
@($dependencies.reusableWorkflows | ForEach-Object { ($_.reference -split '/')[0..1] -join '/' })
$githubActions = Get-WorkflowActionPin (Join-Path $repositoryRoot '.github\workflows') $pinnedElsewhere
$now = [DateTimeOffset]::UtcNow
$drift = [Collections.Generic.List[object]]::new()

function Get-GitHubRelease {
    param(
        [string] $Repository
    )

    $items = Invoke-RestMethod -Headers $headers -Uri "https://api.github.com/repos/$Repository/releases?per_page=100"
    foreach ($release in $items) {
        if (-not $release.draft -and -not $release.prerelease) {
            Write-Output $release
        }
    }
}

function Get-LatestRelease {
    param(
        [object[]] $Releases
    )

    $Releases | Sort-Object { [version]$_.tag_name.TrimStart('v') } -Descending | Select-Object -First 1
}

function Get-FirstUnadoptedReleaseDate {
    param(
        [object[]] $Releases,
        [string] $PinnedVersion
    )

    $pinned = [version]$PinnedVersion
    $pending = @($Releases | Where-Object { [version]$_.tag_name.TrimStart('v') -gt $pinned })
    if ($pending.Count -eq 0) {
        return $null
    }
    [DateTimeOffset](($pending | Sort-Object { [DateTimeOffset]$_.published_at } | Select-Object -First 1).published_at)
}

function Get-ReleaseForVersion {
    param(
        [object[]] $Releases,
        [string] $Version,
        [string] $Repository
    )

    $releaseMatches = @($Releases | Where-Object { $_.tag_name.TrimStart('v') -eq $Version })
    if ($releaseMatches.Count -ne 1) {
        throw "Official repository $Repository does not have exactly one release for pinned version $Version"
    }
    $releaseMatches[0]
}

function Get-GitHubTagCommit {
    param(
        [string] $Repository,
        [string] $Tag
    )

    $reference = Invoke-RestMethod -Headers $headers -Uri "https://api.github.com/repos/$Repository/git/ref/tags/$Tag"
    $object = $reference.object
    for ($depth = 0; $depth -lt 10; $depth++) {
        if ($object.type -eq 'commit' -and $object.sha -match '^[0-9a-f]{40}$') {
            return $object.sha
        }
        if ($object.type -ne 'tag' -or $object.sha -notmatch '^[0-9a-f]{40}$') {
            throw "Unsupported GitHub tag object for $Repository@$Tag`: $($object.type) $($object.sha)"
        }
        $tagObject = Invoke-RestMethod `
            -Headers $headers `
            -Uri "https://api.github.com/repos/$Repository/git/tags/$($object.sha)"
        $object = $tagObject.object
    }
    throw "GitHub tag nesting exceeds the supported depth for $Repository@$Tag"
}

function Get-OfficialImageIndexDigest {
    param(
        [string] $Reference
    )

    $inspection = & docker buildx imagetools inspect $Reference 2>&1
    if ($LASTEXITCODE -ne 0) {
        throw "Unable to inspect official image $Reference`: $inspection"
    }
    $match = [regex]::Match(($inspection -join "`n"), '(?m)^Digest:\s+(sha256:[0-9a-f]{64})$')
    if (-not $match.Success) {
        throw "Official image inspection did not return an index digest: $Reference"
    }
    $match.Groups[1].Value
}

function Get-OfficialLinuxAmd64Digest {
    param(
        [string] $Reference
    )

    $raw = & docker buildx imagetools inspect $Reference --raw 2>&1
    if ($LASTEXITCODE -ne 0) {
        throw "Unable to inspect official image manifest $Reference`: $raw"
    }
    $index = ($raw -join "`n") | ConvertFrom-Json
    $platformManifests = @($index.manifests | Where-Object {
            $_.platform.os -eq 'linux' -and $_.platform.architecture -eq 'amd64'
        })
    if ($platformManifests.Count -ne 1 -or $platformManifests[0].digest -notmatch '^sha256:[0-9a-f]{64}$') {
        throw "Official image does not have exactly one linux/amd64 manifest: $Reference"
    }
    $platformManifests[0].digest
}

function Add-Drift {
    param(
        [string] $Name,
        [string] $Pinned,
        [string] $Latest,
        [DateTimeOffset] $PublishedAt,
        [string] $Source,
        [bool] $Critical = $false
    )

    if ($Pinned -eq $Latest) {
        return
    }

    $ageDays = [Math]::Max(0, [Math]::Floor(($now - $PublishedAt).TotalDays))
    $drift.Add([ordered]@{
            dependency = $Name
            pinned = $Pinned
            latest = $Latest
            publishedAt = $PublishedAt.ToString('o')
            ageDays = $ageDays
            critical = $Critical
            hardFail = $Critical -or $ageDays -ge $HardFailAfterDays
            source = $Source
        })
}

function Add-IntegrityDrift {
    param(
        [string] $Name,
        [string] $Pinned,
        [string] $Observed,
        [DateTimeOffset] $PublishedAt,
        [string] $Source
    )

    if ($Pinned -eq $Observed) {
        return
    }
    $drift.Add([ordered]@{
            dependency = $Name
            pinned = $Pinned
            latest = $Observed
            publishedAt = $PublishedAt.ToString('o')
            ageDays = 0
            critical = $true
            hardFail = $true
            source = $Source
        })
}

$runnerDeprecationRaw = Get-RunnerVersionDeprecation `
    -Repository $Repository `
    -Version $runnerBase.version `
    -Headers $headers
$runnerDeprecation = Resolve-RunnerDeprecationStatus `
    -Deprecation $runnerDeprecationRaw `
    -PinnedVersion $runnerBase.version `
    -Now $now `
    -LeadDays $RunnerDeprecationLeadDays
if ($runnerDeprecation.diagnostic) {
    Write-Warning $runnerDeprecation.diagnostic
} elseif ($runnerDeprecation.advisory) {
    Write-Warning $runnerDeprecation.advisory
}
if ($null -ne $runnerDeprecation.driftEntry) {
    $drift.Add($runnerDeprecation.driftEntry)
}

$runnerReleases = @(Get-GitHubRelease 'actions/runner')
$effectiveRunnerCooldownDays = if ($runnerDeprecation.overrideCooldown) { 0 } else { $RunnerCooldownDays }
$effectiveRunnerMajorCooldownDays = if ($runnerDeprecation.overrideCooldown) { 0 } else { $RunnerMajorCooldownDays }
$runnerCandidates = Get-RunnerAdoptionCandidate $runnerReleases $runnerBase.version $now `
    $effectiveRunnerCooldownDays $effectiveRunnerMajorCooldownDays
$runner = Get-LatestRelease $runnerCandidates.eligible
$runnerPendingDate = Get-FirstUnadoptedReleaseDate $runnerCandidates.eligible $runnerBase.version
$runnerDriftDate = if ($runnerPendingDate) { $runnerPendingDate } else { [DateTimeOffset]$runner.published_at }
$runnerCritical = $runnerCandidates.critical -or $runnerDeprecation.overrideCooldown
Add-Drift `
    -Name 'actions-runner' `
    -Pinned $runnerBase.version `
    -Latest $runner.tag_name.TrimStart('v') `
    -PublishedAt $runnerDriftDate `
    -Source $runner.html_url `
    -Critical $runnerCritical

$pinnedRunnerRelease = Get-ReleaseForVersion `
    -Releases $runnerReleases `
    -Version $runnerBase.version `
    -Repository 'actions/runner'
$runnerAssetName = "actions-runner-linux-x64-$($runnerBase.version).tar.gz"
$runnerAsset = $pinnedRunnerRelease.assets | Where-Object { $_.name -eq $runnerAssetName }
if (-not $runnerAsset -or $runnerAsset.digest -notmatch '^sha256:[0-9a-f]{64}$') {
    throw "Official runner release is missing a checksummed $runnerAssetName asset"
}
$runnerNotesDigest = [regex]::Match(
    $pinnedRunnerRelease.body,
    '<!-- BEGIN SHA linux-x64 -->([0-9a-f]{64})<!-- END SHA linux-x64 -->')
if (-not $runnerNotesDigest.Success) {
    throw "Official runner release notes do not publish a linux-x64 SHA-256: $($pinnedRunnerRelease.html_url)"
}
Add-IntegrityDrift `
    -Name 'actions-runner-archive-digest' `
    -Pinned "sha256:$($runnerNotesDigest.Groups[1].Value)" `
    -Observed $runnerAsset.digest `
    -PublishedAt ([DateTimeOffset]$pinnedRunnerRelease.published_at) `
    -Source $runnerAsset.browser_download_url

$scaleSetReleases = Get-GitHubRelease 'actions/scaleset'
$scaleSet = Get-LatestRelease $scaleSetReleases
$scaleSetPendingDate = Get-FirstUnadoptedReleaseDate $scaleSetReleases $dependencies.scaleSetClient.version
$scaleSetDriftDate = if ($scaleSetPendingDate) { $scaleSetPendingDate } else { [DateTimeOffset]$scaleSet.published_at }
Add-Drift `
    -Name 'actions-scaleset' `
    -Pinned $dependencies.scaleSetClient.version `
    -Latest $scaleSet.tag_name.TrimStart('v') `
    -PublishedAt $scaleSetDriftDate `
    -Source $scaleSet.html_url
$pinnedScaleSetRelease = Get-ReleaseForVersion `
    -Releases $scaleSetReleases `
    -Version $dependencies.scaleSetClient.version `
    -Repository 'actions/scaleset'
$scaleSetCommit = Get-GitHubTagCommit 'actions/scaleset' $pinnedScaleSetRelease.tag_name
Add-IntegrityDrift `
    -Name 'actions-scaleset-tag-commit' `
    -Pinned $dependencies.scaleSetClient.commit `
    -Observed $scaleSetCommit `
    -PublishedAt ([DateTimeOffset]$pinnedScaleSetRelease.published_at) `
    -Source $pinnedScaleSetRelease.html_url

foreach ($builder in @(
        @{
            Name = 'docker-buildx'
            Repository = 'docker/buildx'
            Manifest = $dependencies.buildx
            Image = $null
        },
        @{
            Name = 'moby-buildkit'
            Repository = 'moby/buildkit'
            Manifest = $dependencies.buildKit
            Image = 'moby/buildkit'
        },
        @{
            Name = 'buildkit-syft-scanner'
            Repository = 'docker/buildkit-syft-scanner'
            Manifest = $dependencies.buildKitSbomScanner
            Image = 'docker/buildkit-syft-scanner'
        }
    )) {
    $releases = Get-GitHubRelease $builder.Repository
    $semanticReleases = @($releases |
            Where-Object { $_.tag_name -match '^v?[0-9]+\.[0-9]+\.[0-9]+$' })
    $latest = Get-LatestRelease $semanticReleases
    if (-not $latest) {
        throw "Official builder repository has no stable semantic release: $($builder.Repository)"
    }
    $pendingDate = Get-FirstUnadoptedReleaseDate $semanticReleases $builder.Manifest.version
    $driftDate = if ($pendingDate) { $pendingDate } else { [DateTimeOffset]$latest.published_at }
    Add-Drift `
        -Name $builder.Name `
        -Pinned $builder.Manifest.version `
        -Latest $latest.tag_name.TrimStart('v') `
        -PublishedAt $driftDate `
        -Source $latest.html_url
    $pinnedRelease = Get-ReleaseForVersion `
        -Releases $semanticReleases `
        -Version $builder.Manifest.version `
        -Repository $builder.Repository

    if ($builder.Name -eq 'docker-buildx') {
        $assetName = "buildx-v$($builder.Manifest.version).linux-amd64"
        $asset = $pinnedRelease.assets | Where-Object name -eq $assetName
        if (-not $asset -or $asset.digest -notmatch '^sha256:[0-9a-f]{64}$') {
            throw "Official Buildx release is missing a checksummed $assetName asset"
        }
        Add-IntegrityDrift `
            -Name 'docker-buildx-linux-amd64-digest' `
            -Pinned "sha256:$($builder.Manifest.linuxAmd64Sha256)" `
            -Observed $asset.digest `
            -PublishedAt ([DateTimeOffset]$pinnedRelease.published_at) `
            -Source $asset.browser_download_url
    } elseif ($builder.Image) {
        $reference = $builder.Manifest.image
        $digest = Get-OfficialImageIndexDigest $reference
        $platformDigest = Get-OfficialLinuxAmd64Digest $reference
        Add-IntegrityDrift `
            -Name "$($builder.Name)-image-digest" `
            -Pinned "$($builder.Manifest.digest) / $($builder.Manifest.linuxAmd64Digest)" `
            -Observed "$digest / $platformDigest" `
            -PublishedAt ([DateTimeOffset]$pinnedRelease.published_at) `
            -Source $pinnedRelease.html_url
    }
}

foreach ($repositoryPin in $dependencies.repositoryPins) {
    $repository = $repositoryPin.repository
    $repo = Invoke-RestMethod -Headers $headers -Uri "https://api.github.com/repos/$repository"
    $latest = Invoke-RestMethod `
        -Headers $headers `
        -Uri "https://api.github.com/repos/$repository/commits/$($repo.default_branch)"
    $comparison = Invoke-RestMethod -Headers $headers -Uri (
        "https://api.github.com/repos/$repository/compare/$($repositoryPin.commit)...$($latest.sha)?per_page=1&page=1"
    )
    if ($comparison.status -eq 'identical') {
        continue
    }
    if ($comparison.status -ne 'ahead' -or $comparison.total_commits -lt 1 -or @($comparison.commits).Count -ne 1) {
        Add-IntegrityDrift `
            -Name "repository-pin-ancestry:$repository" `
            -Pinned $repositoryPin.commit `
            -Observed $latest.sha `
            -PublishedAt ([DateTimeOffset]$latest.commit.committer.date) `
            -Source $repositoryPin.source
        continue
    }
    $firstUnadoptedDate = [DateTimeOffset]$comparison.commits[0].commit.committer.date
    Add-Drift `
        -Name "repository-pin:$repository" `
        -Pinned $repositoryPin.commit `
        -Latest $latest.sha `
        -PublishedAt $firstUnadoptedDate `
        -Source $repositoryPin.source
}

foreach ($action in $githubActions) {
    $actionReleases = Get-GitHubRelease $action.repository
    $semanticActionReleases = @($actionReleases |
            Where-Object { $_.tag_name -match '^v?[0-9]+\.[0-9]+\.[0-9]+$' })
    $latestAction = Get-LatestRelease $semanticActionReleases
    if (-not $latestAction) {
        throw "Official GitHub Action repository has no stable semantic release: $($action.repository)"
    }
    $pendingDate = Get-FirstUnadoptedReleaseDate $semanticActionReleases $action.version
    $driftDate = if ($pendingDate) { $pendingDate } else { [DateTimeOffset]$latestAction.published_at }
    Add-Drift `
        -Name "github-action:$($action.repository)" `
        -Pinned $action.version `
        -Latest $latestAction.tag_name.TrimStart('v') `
        -PublishedAt $driftDate `
        -Source $latestAction.html_url

    $pinnedActionRelease = Get-ReleaseForVersion `
        -Releases $semanticActionReleases `
        -Version $action.version `
        -Repository $action.repository
    $pinnedTagCommit = Get-GitHubTagCommit $action.repository $pinnedActionRelease.tag_name
    Add-IntegrityDrift `
        -Name "github-action-tag:$($action.repository)" `
        -Pinned $action.commit `
        -Observed $pinnedTagCommit `
        -PublishedAt ([DateTimeOffset]$pinnedActionRelease.published_at) `
        -Source $pinnedActionRelease.html_url
}

$syftReleases = Get-GitHubRelease 'anchore/syft'
$syft = Get-LatestRelease $syftReleases
$syftPendingDate = Get-FirstUnadoptedReleaseDate $syftReleases $dependencies.syft.version
$syftDriftDate = if ($syftPendingDate) { $syftPendingDate } else { [DateTimeOffset]$syft.published_at }
Add-Drift `
    -Name 'syft' `
    -Pinned $dependencies.syft.version `
    -Latest $syft.tag_name.TrimStart('v') `
    -PublishedAt $syftDriftDate `
    -Source $syft.html_url
$pinnedSyftRelease = Get-ReleaseForVersion `
    -Releases $syftReleases `
    -Version $dependencies.syft.version `
    -Repository 'anchore/syft'
$pinnedSyftImage = $dependencies.syft.image
$syftInspect = & docker buildx imagetools inspect $pinnedSyftImage 2>&1
if ($LASTEXITCODE -ne 0) {
    throw "Unable to inspect official Syft image $pinnedSyftImage`: $syftInspect"
}
$syftDigestMatch = [regex]::Match(($syftInspect -join "`n"), '(?m)^Digest:\s+(sha256:[0-9a-f]{64})$')
if (-not $syftDigestMatch.Success) {
    throw "Official Syft image inspection did not return an index digest: $pinnedSyftImage"
}
$observedSyftDigest = $syftDigestMatch.Groups[1].Value
Add-IntegrityDrift `
    -Name 'syft-image-digest' `
    -Pinned $dependencies.syft.digest `
    -Observed $observedSyftDigest `
    -PublishedAt ([DateTimeOffset]$pinnedSyftRelease.published_at) `
    -Source 'https://github.com/anchore/syft/pkgs/container/syft'

$vulnVersionsResponse = Invoke-WebRequest -Uri 'https://proxy.golang.org/golang.org/x/vuln/@v/list'
$vulnVersions = @($vulnVersionsResponse.Content -split "`n" | Where-Object {
        $_ -match '^v[0-9]+\.[0-9]+\.[0-9]+$'
    })
$latestVulnVersion = $vulnVersions | Sort-Object { [version]$_.TrimStart('v') } -Descending | Select-Object -First 1
$pendingVulnVersions = @($vulnVersions | Where-Object {
        [version]$_.TrimStart('v') -gt [version]$dependencies.govulncheck.version
    })
$vulnInfo = Invoke-RestMethod -Uri "https://proxy.golang.org/golang.org/x/vuln/@v/$latestVulnVersion.info"
$vulnDriftDate = [DateTimeOffset]$vulnInfo.Time
if ($pendingVulnVersions.Count -gt 0) {
    $vulnDates = foreach ($version in $pendingVulnVersions) {
        $info = Invoke-RestMethod -Uri "https://proxy.golang.org/golang.org/x/vuln/@v/$version.info"
        [DateTimeOffset]$info.Time
    }
    $vulnDriftDate = $vulnDates | Sort-Object | Select-Object -First 1
}
Add-Drift `
    -Name 'govulncheck' `
    -Pinned $dependencies.govulncheck.version `
    -Latest $latestVulnVersion.TrimStart('v') `
    -PublishedAt $vulnDriftDate `
    -Source "https://pkg.go.dev/golang.org/x/vuln/cmd/govulncheck@$latestVulnVersion"

$hostedManifestPath = 'images/ubuntu/Ubuntu2404-Readme.md'
$hostedManifestCommits = Invoke-RestMethod `
    -Headers $headers `
    -Uri "https://api.github.com/repos/actions/runner-images/commits?path=$hostedManifestPath&per_page=1"
$hostedManifestCommit = $hostedManifestCommits[0]
$hostedManifestSha = $hostedManifestCommit.sha
$hostedManifestPage = "https://github.com/actions/runner-images/blob/$hostedManifestSha/$hostedManifestPath"
$hostedManifest = Invoke-RestMethod `
    -Uri "https://raw.githubusercontent.com/actions/runner-images/$hostedManifestSha/$hostedManifestPath"
$hostedPowerShellMatch = [regex]::Match($hostedManifest, '(?m)^- PowerShell ([0-9]+\.[0-9]+\.[0-9]+)\s*$')
if (-not $hostedPowerShellMatch.Success) {
    throw (
        'Official Ubuntu 24.04 hosted-image manifest does not contain a parseable PowerShell version: ' +
        $hostedManifestSha)
}
$hostedPowerShellVersion = $hostedPowerShellMatch.Groups[1].Value
$powerShellReleases = Get-GitHubRelease 'PowerShell/PowerShell'
if (Test-VersionBehindFloor $dependencies.powerShell.version $hostedPowerShellVersion) {
    $powerShell = Invoke-RestMethod `
        -Headers $headers `
        -Uri "https://api.github.com/repos/PowerShell/PowerShell/releases/tags/v$hostedPowerShellVersion"
    $eligiblePowerShellReleases = @($powerShellReleases | Where-Object {
            $_.tag_name -match '^v[0-9]+\.[0-9]+\.[0-9]+$' -and
            [version]$_.tag_name.TrimStart('v') -le [version]$hostedPowerShellVersion
        })
    $powerShellPendingDate = Get-FirstUnadoptedReleaseDate $eligiblePowerShellReleases $dependencies.powerShell.version
    $powerShellDriftDate = if ($powerShellPendingDate) {
        $powerShellPendingDate
    } else {
        [DateTimeOffset]$powerShell.published_at
    }
    Add-Drift `
        -Name 'github-hosted-powershell' `
        -Pinned $dependencies.powerShell.version `
        -Latest $hostedPowerShellVersion `
        -PublishedAt $powerShellDriftDate `
        -Source $hostedManifestPage
}
$pinnedPowerShellRelease = Get-ReleaseForVersion `
    -Releases $powerShellReleases `
    -Version $dependencies.powerShell.version `
    -Repository 'PowerShell/PowerShell'
$powerShellAssetName = "powershell-$($dependencies.powerShell.version)-linux-x64.tar.gz"
$powerShellAsset = $pinnedPowerShellRelease.assets | Where-Object { $_.name -eq $powerShellAssetName }
if (-not $powerShellAsset -or $powerShellAsset.digest -notmatch '^sha256:[0-9a-f]{64}$') {
    throw "Official PowerShell release is missing a checksummed $powerShellAssetName asset"
}
Add-IntegrityDrift `
    -Name 'powershell-archive-digest' `
    -Pinned "sha256:$($dependencies.powerShell.linuxX64ArchiveSha256)" `
    -Observed $powerShellAsset.digest `
    -PublishedAt ([DateTimeOffset]$pinnedPowerShellRelease.published_at) `
    -Source $powerShellAsset.browser_download_url

$hostedGhMatch = [regex]::Match($hostedManifest, '(?m)^- GitHub CLI ([0-9]+\.[0-9]+\.[0-9]+)\s*$')
if (-not $hostedGhMatch.Success) {
    throw (
        'Official Ubuntu 24.04 hosted-image manifest does not contain a parseable GitHub CLI version: ' +
        $hostedManifestSha)
}
$hostedGhVersion = $hostedGhMatch.Groups[1].Value
$ghReleases = Get-GitHubRelease 'cli/cli'
if (Test-VersionBehindFloor $dependencies.gh.version $hostedGhVersion) {
    $gh = Invoke-RestMethod `
        -Headers $headers `
        -Uri "https://api.github.com/repos/cli/cli/releases/tags/v$hostedGhVersion"
    $eligibleGhReleases = @($ghReleases | Where-Object {
            $_.tag_name -match '^v[0-9]+\.[0-9]+\.[0-9]+$' -and
            [version]$_.tag_name.TrimStart('v') -le [version]$hostedGhVersion
        })
    $ghPendingDate = Get-FirstUnadoptedReleaseDate $eligibleGhReleases $dependencies.gh.version
    $ghDriftDate = if ($ghPendingDate) { $ghPendingDate } else { [DateTimeOffset]$gh.published_at }
    Add-Drift `
        -Name 'github-hosted-gh' `
        -Pinned $dependencies.gh.version `
        -Latest $hostedGhVersion `
        -PublishedAt $ghDriftDate `
        -Source $hostedManifestPage
}
$pinnedGhRelease = Get-ReleaseForVersion -Releases $ghReleases -Version $dependencies.gh.version -Repository 'cli/cli'
$ghAssetName = "gh_$($dependencies.gh.version)_linux_amd64.tar.gz"
$ghAsset = $pinnedGhRelease.assets | Where-Object { $_.name -eq $ghAssetName }
if (-not $ghAsset -or $ghAsset.digest -notmatch '^sha256:[0-9a-f]{64}$') {
    throw "Official GitHub CLI release is missing a checksummed $ghAssetName asset"
}
Add-IntegrityDrift `
    -Name 'gh-archive-digest' `
    -Pinned "sha256:$($dependencies.gh.linuxAmd64ArchiveSha256)" `
    -Observed $ghAsset.digest `
    -PublishedAt ([DateTimeOffset]$pinnedGhRelease.published_at) `
    -Source $ghAsset.browser_download_url

$nodeReleases = Invoke-RestMethod -Uri 'https://nodejs.org/dist/index.json'
$nodeLtsReleases = @($nodeReleases | Where-Object { $_.lts -and $_.lts -ne $false })
$node = $nodeLtsReleases |
    Sort-Object { [version]$_.version.TrimStart('v') } -Descending |
    Select-Object -First 1
if (-not $node) {
    throw 'The official Node.js release index contains no LTS release'
}
$pendingNodeReleases = @($nodeLtsReleases | Where-Object {
        [version]$_.version.TrimStart('v') -gt [version]$dependencies.node.version
    })
$nodeDriftRelease = if ($pendingNodeReleases.Count -gt 0) {
    $pendingNodeReleases | Sort-Object { [DateTimeOffset]::Parse("$($_.date)T00:00:00Z") } | Select-Object -First 1
} else {
    $node
}
$nodeDriftDate = [DateTimeOffset]::Parse("$($nodeDriftRelease.date)T00:00:00Z")
Add-Drift `
    -Name 'node-lts' `
    -Pinned $dependencies.node.version `
    -Latest $node.version.TrimStart('v') `
    -PublishedAt $nodeDriftDate `
    -Source "https://nodejs.org/dist/$($node.version)/"

$goReleases = Invoke-RestMethod -Uri 'https://go.dev/dl/?mode=json&include=all'
$go = $goReleases | Where-Object { $_.stable } | Select-Object -First 1
$goCommit = Invoke-RestMethod -Headers $headers -Uri "https://api.github.com/repos/golang/go/commits/$($go.version)"
$goTags = Invoke-RestMethod -Headers $headers -Uri 'https://api.github.com/repos/golang/go/tags?per_page=100'
$pendingGoTags = @($goTags | Where-Object {
        $_.name -match '^go[0-9]+\.[0-9]+\.[0-9]+$' -and
        [version]$_.name.TrimStart('go') -gt [version]$dependencies.go.version -and
        [version]$_.name.TrimStart('go') -le [version]$go.version.TrimStart('go')
    })
$goDriftDate = [DateTimeOffset]$goCommit.commit.committer.date
if ($pendingGoTags.Count -gt 0) {
    $pendingGoDates = foreach ($tag in $pendingGoTags) {
        $commit = Invoke-RestMethod -Headers $headers -Uri "https://api.github.com/repos/golang/go/commits/$($tag.name)"
        [DateTimeOffset]$commit.commit.committer.date
    }
    $goDriftDate = $pendingGoDates | Sort-Object | Select-Object -First 1
}
Add-Drift `
    -Name 'go' `
    -Pinned $dependencies.go.version `
    -Latest $go.version.TrimStart('go') `
    -PublishedAt $goDriftDate `
    -Source 'https://go.dev/dl/'
$pinnedGoRelease = $goReleases |
    Where-Object { $_.version -eq "go$($dependencies.go.version)" } |
    Select-Object -First 1
if (-not $pinnedGoRelease) {
    throw "Official Go release catalog does not contain pinned release go$($dependencies.go.version)"
}
$goAsset = $pinnedGoRelease.files |
    Where-Object { $_.os -eq 'linux' -and $_.arch -eq 'amd64' -and $_.kind -eq 'archive' } |
    Select-Object -First 1
if (-not $goAsset -or $goAsset.sha256 -notmatch '^[0-9a-f]{64}$') {
    throw "Official Go release is missing a checksummed linux-amd64 archive for $($dependencies.go.version)"
}
Add-IntegrityDrift `
    -Name 'go-archive-digest' `
    -Pinned "sha256:$($dependencies.go.linuxAmd64ArchiveSha256)" `
    -Observed "sha256:$($goAsset.sha256)" `
    -PublishedAt $goDriftDate `
    -Source "https://go.dev/dl/$($goAsset.filename)"

$uvReleases = Get-GitHubRelease 'astral-sh/uv'
$uv = Get-LatestRelease $uvReleases
$uvPendingDate = Get-FirstUnadoptedReleaseDate $uvReleases $dependencies.uv.version
$uvDriftDate = if ($uvPendingDate) { $uvPendingDate } else { [DateTimeOffset]$uv.published_at }
Add-Drift `
    -Name 'uv' `
    -Pinned $dependencies.uv.version `
    -Latest $uv.tag_name.TrimStart('v') `
    -PublishedAt $uvDriftDate `
    -Source $uv.html_url
$pinnedUvRelease = Get-ReleaseForVersion `
    -Releases $uvReleases `
    -Version $dependencies.uv.version `
    -Repository 'astral-sh/uv'
$uvAssetName = 'uv-x86_64-unknown-linux-gnu.tar.gz'
$uvAsset = $pinnedUvRelease.assets | Where-Object { $_.name -eq $uvAssetName }
if (-not $uvAsset -or $uvAsset.digest -notmatch '^sha256:[0-9a-f]{64}$') {
    throw "Official uv release is missing a checksummed $uvAssetName asset"
}
Add-IntegrityDrift `
    -Name 'uv-archive-digest' `
    -Pinned "sha256:$($dependencies.uv.linuxX64ArchiveSha256)" `
    -Observed $uvAsset.digest `
    -PublishedAt ([DateTimeOffset]$pinnedUvRelease.published_at) `
    -Source $uvAsset.browser_download_url

$runnerImage = $runnerBase.image
$inspect = & docker buildx imagetools inspect $runnerImage 2>&1
if ($LASTEXITCODE -ne 0) {
    throw "Unable to inspect official runner image $runnerImage`: $inspect"
}
$digestMatch = [regex]::Match(($inspect -join "`n"), '(?m)^Digest:\s+(sha256:[0-9a-f]{64})$')
if (-not $digestMatch.Success) {
    throw "Official runner image inspection did not return an index digest: $runnerImage"
}
$observedRunnerDigest = $digestMatch.Groups[1].Value
Add-IntegrityDrift `
    -Name 'actions-runner-image-digest' `
    -Pinned $runnerBase.digest `
    -Observed $observedRunnerDigest `
    -PublishedAt ([DateTimeOffset]$pinnedRunnerRelease.published_at) `
    -Source 'https://github.com/actions/actions-runner/pkgs/container/actions-runner'

$report = [ordered]@{
    schemaVersion = 1
    checkedAt = $now.ToString('o')
    hardFailAfterDays = $HardFailAfterDays
    runnerCooldownDays = $RunnerCooldownDays
    runnerMajorCooldownDays = $RunnerMajorCooldownDays
    runnerDeprecationLeadDays = $RunnerDeprecationLeadDays
    runnerDeprecation = [ordered]@{
        version = $runnerDeprecation.version
        status = $runnerDeprecation.status
        available = $runnerDeprecation.available
        leadDays = $runnerDeprecation.leadDays
        registrationDeprecatesAt = $runnerDeprecation.registrationDeprecatesAt
        runtimeDeprecatesAt = $runnerDeprecation.runtimeDeprecatesAt
        earliestDeprecatesAt = $runnerDeprecation.earliestDeprecatesAt
        daysRemaining = $runnerDeprecation.daysRemaining
        overrideCooldown = $runnerDeprecation.overrideCooldown
        advisory = $runnerDeprecation.advisory
        diagnostic = $runnerDeprecation.diagnostic
        source = $runnerDeprecation.source
    }
    hasDrift = $drift.Count -gt 0
    hardFail = @($drift | Where-Object hardFail).Count -gt 0
    drift = $drift
    cooldownHeld = @($runnerCandidates.held)
}

$parent = Split-Path -Parent $OutputPath
if ($parent) {
    New-Item -ItemType Directory -Force -Path $parent | Out-Null
}
[IO.File]::WriteAllText($OutputPath, "$(($report | ConvertTo-Json -Depth 8))`n", [Text.UTF8Encoding]::new($false))

$report | ConvertTo-Json -Depth 8
