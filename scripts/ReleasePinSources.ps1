function Get-RunnerBasePin {
    param(
        [string] $Dockerfile
    )

    $lines = Get-Content -LiteralPath $Dockerfile
    $from = @($lines | Select-String -Pattern '^FROM\s')
    $pattern = (
        '^FROM (?<image>ghcr\.io/actions/actions-runner:' +
        '(?<version>(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)))' +
        '@(?<digest>sha256:[0-9a-f]{64})\s*$')
    if ($from.Count -ne 1 -or $from[0].Line -notmatch $pattern) {
        throw (
            "$Dockerfile must have exactly one FROM line, of the form " +
            'FROM ghcr.io/actions/actions-runner:<version>@sha256:<digest>')
    }
    [pscustomobject]@{
        image = $Matches.image
        version = $Matches.version
        digest = $Matches.digest
        source = "https://github.com/actions/runner/releases/tag/v$($Matches.version)"
    }
}

function Test-UnpinnedOwner {
    param(
        [string] $Reference
    )

    $owner = ($Reference -split '/', 2)[0]
    $owner -cin @(
        'melodic-software', 'actions', 'github', 'dependabot', 'microsoft', 'azure', 'Azure', 'anthropics', 'openai'
    )
}

function Test-VersionBehindFloor {
    param(
        [string] $PinnedVersion,
        [string] $FloorVersion
    )

    [version]$PinnedVersion -lt [version]$FloorVersion
}

function Get-WorkflowActionPin {
    param(
        [string] $WorkflowDirectory,
        [string[]] $ExcludedRepositories = @()
    )

    $pins = [ordered]@{}
    foreach ($file in Get-ChildItem -LiteralPath $WorkflowDirectory -Filter '*.yml' -File | Sort-Object Name) {
        $lines = @(Get-Content -LiteralPath $file.FullName)
        $lineNumber = 0
        foreach ($line in $lines) {
            $lineNumber++
            if ($line -notmatch '^\s*(?:-\s+)?uses:\s*(?<reference>[^\s#]+)(?<rest>.*)$') {
                continue
            }
            $reference = $Matches.reference
            $rest = $Matches.rest
            if ($reference.StartsWith('./')) {
                continue
            }
            $repository = ($reference -split '@', 2)[0] -replace '^([^/]+/[^/]+).*$', '$1'
            if ($ExcludedRepositories -contains $repository) {
                continue
            }
            if (Test-UnpinnedOwner $reference) {
                continue
            }
            $location = "$($file.Name):$lineNumber"
            if ($reference -notmatch '@(?<commit>[0-9a-f]{40})$' ) {
                throw "$location pins $reference, not a full commit SHA"
            }
            $commit = $Matches.commit
            if ($rest -notmatch '^\s+#\s+v(?<version>(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*))\s*$') {
                throw "$location pins $repository without a same-line '# vX.Y.Z' release comment"
            }
            $version = $Matches.version
            if ($pins.Contains($repository)) {
                $first = $pins[$repository]
                if ($first.commit -ne $commit -or $first.version -ne $version) {
                    throw (
                        "$location pins $repository@$commit # v$version, but $($first.location) pins " +
                        "$($first.commit) # v$($first.version); every use must name one release")
                }
                continue
            }
            $pins[$repository] = [pscustomobject]@{
                repository = $repository
                version = $version
                commit = $commit
                location = $location
            }
        }
    }
    @($pins.Values)
}

function Get-RunnerAdoptionCandidate {
    param(
        [object[]] $Releases,
        [string] $PinnedVersion,
        [DateTimeOffset] $Now,
        [int] $CooldownDays,
        [int] $MajorCooldownDays
    )

    $pinned = [version]$PinnedVersion
    $criticalPattern = '(?i)\bcritical\b|\bsecurity\b|CVE-[0-9]{4}-[0-9]+'
    $newer = @($Releases | Where-Object { [version]$_.tag_name.TrimStart('v') -gt $pinned })
    $critical = @($newer | Where-Object { $_.body -match $criticalPattern }).Count -gt 0
    $eligible = [Collections.Generic.List[object]]::new()
    $held = [Collections.Generic.List[object]]::new()
    foreach ($release in $Releases) {
        $version = [version]$release.tag_name.TrimStart('v')
        if ($version -le $pinned -or $release.body -match $criticalPattern) {
            $eligible.Add($release)
            continue
        }
        $days = if ($version.Major -gt $pinned.Major) { $MajorCooldownDays } else { $CooldownDays }
        $eligibleAt = ([DateTimeOffset]$release.published_at).AddDays($days)
        if ($Now -ge $eligibleAt) {
            $eligible.Add($release)
        } else {
            $held.Add([ordered]@{
                    dependency = 'actions-runner'
                    version = $version.ToString()
                    publishedAt = ([DateTimeOffset]$release.published_at).ToString('o')
                    cooldownDays = $days
                    eligibleAt = $eligibleAt.ToString('o')
                    source = $release.html_url
                })
        }
    }
    [pscustomobject]@{
        critical = $critical
        eligible = $eligible.ToArray()
        held = $held.ToArray()
    }
}
