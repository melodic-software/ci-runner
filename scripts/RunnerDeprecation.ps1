function ConvertTo-RunnerDeprecationTimestamp {
    [CmdletBinding()]
    [OutputType([DateTimeOffset])]
    param(
        [object] $Value,
        [Parameter(Mandatory)]
        [string] $FieldName
    )

    if ($null -eq $Value) {
        return $null
    }
    if ($Value -is [DateTimeOffset]) {
        return $Value.ToUniversalTime()
    }
    if ($Value -is [DateTime]) {
        return [DateTimeOffset]::new($Value.ToUniversalTime(), [TimeSpan]::Zero)
    }

    $text = ([string]$Value).Trim()
    if ([string]::IsNullOrWhiteSpace($text)) {
        return $null
    }

    $parsed = [DateTimeOffset]::MinValue
    $styles = [Globalization.DateTimeStyles]::AssumeUniversal -bor [Globalization.DateTimeStyles]::AdjustToUniversal
    if (-not [DateTimeOffset]::TryParse($text, [Globalization.CultureInfo]::InvariantCulture, $styles, [ref]$parsed)) {
        throw "Runner deprecation API returned an unparsable $FieldName timestamp: $text"
    }
    return $parsed
}

function Get-HttpHeaderValue {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory)]
        [object] $Headers,
        [Parameter(Mandatory)]
        [string] $Name
    )

    $values = $null
    if ($Headers.TryGetValues($Name, [ref]$values)) {
        return (@($values) -join ',')
    }
    return $null
}

function Get-RunnerDeprecationErrorDetail {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory)]
        [System.Management.Automation.ErrorRecord] $ErrorRecord,
        [Parameter(Mandatory)]
        [string] $Version
    )

    $exception = $ErrorRecord.Exception
    $responseProperty = $exception.PSObject.Properties['Response']
    if ($null -ne $responseProperty -and $null -ne $responseProperty.Value) {
        $response = $responseProperty.Value
        $statusCode = [int]$response.StatusCode
        $responseHeaders = $response.Headers
        $remaining = if ($null -ne $responseHeaders) {
            Get-HttpHeaderValue -Headers $responseHeaders -Name 'X-RateLimit-Remaining'
        }
        $retryAfter = if ($null -ne $responseHeaders) {
            Get-HttpHeaderValue -Headers $responseHeaders -Name 'Retry-After'
        }
        $errorDetailText = if ($null -ne $ErrorRecord.ErrorDetails) {
            [string]$ErrorRecord.ErrorDetails.Message
        } else {
            ''
        }
        $mentionsRateLimit = ($exception.Message -match '(?i)rate limit') -or ($errorDetailText -match '(?i)rate limit')
        $isRateLimit = ($statusCode -eq 429) -or (
            $statusCode -eq 403 -and
            ($remaining -eq '0' -or -not [string]::IsNullOrWhiteSpace($retryAfter) -or $mentionsRateLimit)
        )
        $isPermissionDenied = ($statusCode -eq 401) -or ($statusCode -eq 403 -and -not $isRateLimit)
        $isTransient = ($statusCode -ge 500 -and $statusCode -le 599) -or $isRateLimit
        $isDegradable = $isTransient -or $isPermissionDenied
        $reason = if ($isPermissionDenied) {
            "HTTP $statusCode; token lacks repository administration:read permission"
        } else {
            "HTTP $statusCode"
        }
        return [pscustomobject]@{
            isDegradable = $isDegradable
            statusCode = $statusCode
            diagnostic = "Runner deprecation check for $Version degraded ($reason): $($exception.Message)"
        }
    }

    $isTransportFailure = (
        ($exception -is [System.Net.Http.HttpRequestException]) -or
        ($exception -is [System.Threading.Tasks.TaskCanceledException]) -or
        ($exception -is [System.TimeoutException]))
    if (-not $isTransportFailure -and $exception -is [System.Net.WebException]) {
        $transientWebStatuses = @(
            [System.Net.WebExceptionStatus]::Timeout,
            [System.Net.WebExceptionStatus]::ConnectFailure,
            [System.Net.WebExceptionStatus]::NameResolutionFailure,
            [System.Net.WebExceptionStatus]::ConnectionClosed,
            [System.Net.WebExceptionStatus]::SendFailure,
            [System.Net.WebExceptionStatus]::ReceiveFailure,
            [System.Net.WebExceptionStatus]::KeepAliveFailure
        )
        $isTransportFailure = $transientWebStatuses -contains $exception.Status
    }

    if ($isTransportFailure) {
        return [pscustomobject]@{
            isDegradable = $true
            statusCode = $null
            diagnostic = "Runner deprecation check for $Version degraded (transport error): $($exception.Message)"
        }
    }

    return [pscustomobject]@{
        isDegradable = $false
        statusCode = $null
        diagnostic = $null
    }
}

function Get-RunnerVersionDeprecation {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory)]
        [string] $Repository,
        [Parameter(Mandatory)]
        [string] $Version,
        [Parameter(Mandatory)]
        [hashtable] $Headers
    )

    if ($Repository -notmatch '^[A-Za-z0-9](?:[A-Za-z0-9._-]*[A-Za-z0-9])?/[A-Za-z0-9._-]+$' -or
        $Repository -match '(^|/)\.\.?($|/)') {
        throw "Invalid GitHub repository identifier for runner deprecation check: $Repository"
    }
    if ($Version -notmatch '^v?(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)$') {
        throw "Invalid runner version for deprecation check: $Version"
    }

    $normalizedVersion = $Version.TrimStart('v')
    $uri = "https://api.github.com/repos/$Repository/actions/runners/deprecations/$normalizedVersion"

    try {
        $response = Invoke-RestMethod -Headers $Headers -Uri $uri
    } catch {
        $detail = Get-RunnerDeprecationErrorDetail -ErrorRecord $_ -Version $normalizedVersion
        if ($detail.isDegradable) {
            return [pscustomobject]@{
                available = $false
                version = $normalizedVersion
                runnerVersion = $null
                registrationDeprecatesAt = $null
                runtimeDeprecatesAt = $null
                source = $uri
                diagnostic = $detail.diagnostic
            }
        }
        throw
    }

    if ($null -eq $response -or
        $null -eq $response.PSObject.Properties['registration_deprecates_at'] -or
        $null -eq $response.PSObject.Properties['runtime_deprecates_at']) {
        throw "Runner deprecation API returned an unexpected payload for $normalizedVersion from $uri"
    }

    $registrationAt = ConvertTo-RunnerDeprecationTimestamp `
        -Value $response.registration_deprecates_at `
        -FieldName 'registration_deprecates_at'
    $runtimeAt = ConvertTo-RunnerDeprecationTimestamp `
        -Value $response.runtime_deprecates_at `
        -FieldName 'runtime_deprecates_at'
    $reportedVersion = if ($null -ne $response.PSObject.Properties['runner_version'] -and $response.runner_version) {
        [string]$response.runner_version
    } else {
        $normalizedVersion
    }

    [pscustomobject]@{
        available = $true
        version = $normalizedVersion
        runnerVersion = $reportedVersion
        registrationDeprecatesAt = $registrationAt
        runtimeDeprecatesAt = $runtimeAt
        source = $uri
        diagnostic = $null
    }
}

function Resolve-RunnerDeprecationStatus {
    [CmdletBinding()]
    param(
        [Parameter(Mandatory)]
        [object] $Deprecation,
        [Parameter(Mandatory)]
        [string] $PinnedVersion,
        [Parameter(Mandatory)]
        [DateTimeOffset] $Now,
        [ValidateRange(0, 3650)]
        [int] $LeadDays = 14
    )

    $source = if ($null -ne $Deprecation.PSObject.Properties['source']) { [string]$Deprecation.source } else { $null }
    if (-not $Deprecation.available) {
        return [pscustomobject]@{
            version = $PinnedVersion
            status = 'unavailable'
            available = $false
            leadDays = $LeadDays
            registrationDeprecatesAt = $null
            runtimeDeprecatesAt = $null
            earliestDeprecatesAt = $null
            daysRemaining = $null
            overrideCooldown = $false
            driftEntry = $null
            advisory = $null
            diagnostic = [string]$Deprecation.diagnostic
            source = $source
        }
    }

    $registrationAt = ConvertTo-RunnerDeprecationTimestamp `
        -Value $Deprecation.registrationDeprecatesAt `
        -FieldName 'registration_deprecates_at'
    $runtimeAt = ConvertTo-RunnerDeprecationTimestamp `
        -Value $Deprecation.runtimeDeprecatesAt `
        -FieldName 'runtime_deprecates_at'

    $registrationIso = if ($null -ne $registrationAt) { $registrationAt.ToUniversalTime().ToString('o') } else { $null }
    $runtimeIso = if ($null -ne $runtimeAt) { $runtimeAt.ToUniversalTime().ToString('o') } else { $null }

    if ($null -eq $registrationAt -and $null -eq $runtimeAt) {
        return [pscustomobject]@{
            version = $PinnedVersion
            status = 'active'
            available = $true
            leadDays = $LeadDays
            registrationDeprecatesAt = $null
            runtimeDeprecatesAt = $null
            earliestDeprecatesAt = $null
            daysRemaining = $null
            overrideCooldown = $false
            driftEntry = $null
            advisory = $null
            diagnostic = $null
            source = $source
        }
    }

    if ($null -ne $registrationAt -and $null -ne $runtimeAt) {
        if ($registrationAt -lt $runtimeAt) {
            $earliest = $registrationAt
            $kind = 'registration'
        } elseif ($runtimeAt -lt $registrationAt) {
            $earliest = $runtimeAt
            $kind = 'runtime'
        } else {
            $earliest = $registrationAt
            $kind = 'registration/runtime'
        }
    } elseif ($null -ne $registrationAt) {
        $earliest = $registrationAt
        $kind = 'registration'
    } else {
        $earliest = $runtimeAt
        $kind = 'runtime'
    }

    $earliestIso = $earliest.ToUniversalTime().ToString('o')
    $earliestDisplay = $earliest.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
    $daysRemaining = [Math]::Round(($earliest - $Now).TotalDays, 2)

    if ($earliest -le $Now) {
        $elapsedDays = [int][Math]::Max(0, [Math]::Floor(($Now - $earliest).TotalDays))
        $driftEntry = [ordered]@{
            dependency = 'actions-runner-deprecation'
            pinned = $PinnedVersion
            latest = "$kind deprecated $earliestDisplay"
            publishedAt = $earliestIso
            ageDays = $elapsedDays
            critical = $true
            hardFail = $true
            source = $source
        }
        return [pscustomobject]@{
            version = $PinnedVersion
            status = 'deprecated'
            available = $true
            leadDays = $LeadDays
            registrationDeprecatesAt = $registrationIso
            runtimeDeprecatesAt = $runtimeIso
            earliestDeprecatesAt = $earliestIso
            daysRemaining = $daysRemaining
            overrideCooldown = $true
            driftEntry = $driftEntry
            advisory = $null
            diagnostic = $null
            source = $source
        }
    }

    if ($earliest -le $Now.AddDays($LeadDays)) {
        $driftEntry = [ordered]@{
            dependency = 'actions-runner-deprecation'
            pinned = $PinnedVersion
            latest = "$kind deprecates $earliestDisplay"
            publishedAt = $earliestIso
            ageDays = 0
            critical = $true
            hardFail = $true
            source = $source
        }
        return [pscustomobject]@{
            version = $PinnedVersion
            status = 'imminent'
            available = $true
            leadDays = $LeadDays
            registrationDeprecatesAt = $registrationIso
            runtimeDeprecatesAt = $runtimeIso
            earliestDeprecatesAt = $earliestIso
            daysRemaining = $daysRemaining
            overrideCooldown = $true
            driftEntry = $driftEntry
            advisory = $null
            diagnostic = $null
            source = $source
        }
    }

    $advisory = (
        "Runner version $PinnedVersion has scheduled $kind deprecation on $earliestDisplay " +
        "($daysRemaining days remaining; exceeds $LeadDays-day lead window).")
    [pscustomobject]@{
        version = $PinnedVersion
        status = 'advisory'
        available = $true
        leadDays = $LeadDays
        registrationDeprecatesAt = $registrationIso
        runtimeDeprecatesAt = $runtimeIso
        earliestDeprecatesAt = $earliestIso
        daysRemaining = $daysRemaining
        overrideCooldown = $false
        driftEntry = $null
        advisory = $advisory
        diagnostic = $null
        source = $source
    }
}
