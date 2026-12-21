BeforeAll {
    Set-StrictMode -Version Latest
    $ErrorActionPreference = 'Stop'

    $script:modulePath = Join-Path $PSScriptRoot 'RunnerDeprecation.ps1'
    $script:pinSourcesPath = Join-Path $PSScriptRoot 'ReleasePinSources.ps1'
    . $script:pinSourcesPath
    if (Test-Path -LiteralPath $script:modulePath) {
        . $script:modulePath
    }

    function script:New-HttpResponseError {
        param(
            [Parameter(Mandatory)]
            [System.Net.HttpStatusCode] $StatusCode,
            [string] $Message = 'Request failed',
            [hashtable] $Headers = @{}
        )

        $response = [System.Net.Http.HttpResponseMessage]::new($StatusCode)
        foreach ($entry in $Headers.GetEnumerator()) {
            $null = $response.Headers.TryAddWithoutValidation([string]$entry.Key, [string]$entry.Value)
        }
        [Microsoft.PowerShell.Commands.HttpResponseException]::new($Message, $response)
    }
}

Describe 'Runner version deprecation API checks' {
    BeforeEach {
        $script:now = [DateTimeOffset]::Parse('2026-12-21T12:00:00Z')
        $script:headers = @{
            Accept = 'application/vnd.github+json'
            'X-GitHub-Api-Version' = '2026-03-10'
            Authorization = 'Bearer test-token-value'
        }
        $script:repo = 'melodic-software/ci-runner'
    }

    Context 'Active runner version (null/null)' {
        It 'queries the repo-scoped endpoint and returns active with no drift or advisory' {
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.339.1'
                    registration_deprecates_at = $null
                    runtime_deprecates_at = $null
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.339.1' -Now $script:now -LeadDays 14

            Should -Invoke Invoke-RestMethod -Times 1 -Exactly -ParameterFilter {
                $Uri -eq 'https://api.github.com/repos/melodic-software/ci-runner/actions/runners/deprecations/2.339.1' -and
                $Headers['X-GitHub-Api-Version'] -eq '2026-03-10'
            }
            $result.available | Should -BeTrue
            $result.status | Should -Be 'active'
            $result.overrideCooldown | Should -BeFalse
            $result.driftEntry | Should -BeNullOrEmpty
            $result.advisory | Should -BeNullOrEmpty
            $result.diagnostic | Should -BeNullOrEmpty
            $result.earliestDeprecatesAt | Should -BeNullOrEmpty
            $result.daysRemaining | Should -BeNullOrEmpty
        }
    }

    Context 'Imminent deprecation (within lead window)' {
        It 'emits a critical hardFail actions-runner-deprecation drift entry when runtime deprecation is within 14 days' {
            $deprecatesAt = $script:now.AddDays(5).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.338.0'
                    registration_deprecates_at = $null
                    runtime_deprecates_at = $deprecatesAt
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.338.0' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.338.0' -Now $script:now -LeadDays 14

            $result.status | Should -Be 'imminent'
            $result.overrideCooldown | Should -BeTrue
            $result.daysRemaining | Should -Be 5
            $result.driftEntry | Should -Not -BeNullOrEmpty
            $result.driftEntry.dependency | Should -Be 'actions-runner-deprecation'
            $result.driftEntry.pinned | Should -Be '2.338.0'
            $result.driftEntry.critical | Should -BeTrue
            $result.driftEntry.hardFail | Should -BeTrue
            $result.driftEntry.ageDays | Should -Be 0
            $result.driftEntry.source | Should -Be 'https://api.github.com/repos/melodic-software/ci-runner/actions/runners/deprecations/2.338.0'
        }

        It 'treats exactly 14 days remaining on registration_deprecates_at as imminent critical hardFail' {
            $deprecatesAt = $script:now.AddDays(14).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.338.0'
                    registration_deprecates_at = $deprecatesAt
                    runtime_deprecates_at = $null
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.338.0' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.338.0' -Now $script:now -LeadDays 14

            $result.status | Should -Be 'imminent'
            $result.overrideCooldown | Should -BeTrue
            $result.driftEntry.critical | Should -BeTrue
            $result.driftEntry.hardFail | Should -BeTrue
            $result.driftEntry.latest | Should -Match 'registration'
        }

        It 'selects the earliest timestamp when both registration and runtime dates are set' {
            $farRegistration = $script:now.AddDays(60).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            $soonRuntime = $script:now.AddDays(7).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.338.0'
                    registration_deprecates_at = $farRegistration
                    runtime_deprecates_at = $soonRuntime
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.338.0' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.338.0' -Now $script:now -LeadDays 14

            $result.status | Should -Be 'imminent'
            $result.daysRemaining | Should -Be 7
            $result.driftEntry.critical | Should -BeTrue
            $result.driftEntry.hardFail | Should -BeTrue
            $result.driftEntry.latest | Should -Match 'runtime'
        }

        It 'respects a custom configurable lead window' {
            $deprecatesAt = $script:now.AddDays(20).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.338.0'
                    registration_deprecates_at = $null
                    runtime_deprecates_at = $deprecatesAt
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.338.0' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.338.0' -Now $script:now -LeadDays 30

            $result.status | Should -Be 'imminent'
            $result.overrideCooldown | Should -BeTrue
            $result.driftEntry.critical | Should -BeTrue
            $result.driftEntry.hardFail | Should -BeTrue
        }

        It 'overrides the 3-day and 7-day runner adoption cooldown when imminent' {
            $releases = @(
                [pscustomobject]@{
                    tag_name = 'v2.338.0'
                    published_at = $script:now.AddDays(-30).ToString('o')
                    body = ''
                    html_url = 'https://github.com/actions/runner/releases/tag/v2.338.0'
                },
                [pscustomobject]@{
                    tag_name = 'v2.339.1'
                    published_at = $script:now.AddDays(-1).ToString('o')
                    body = 'Routine release'
                    html_url = 'https://github.com/actions/runner/releases/tag/v2.339.1'
                },
                [pscustomobject]@{
                    tag_name = 'v3.0.0'
                    published_at = $script:now.AddDays(-2).ToString('o')
                    body = 'Major release'
                    html_url = 'https://github.com/actions/runner/releases/tag/v3.0.0'
                }
            )

            $deprecatesAt = $script:now.AddDays(5).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.338.0'
                    registration_deprecates_at = $null
                    runtime_deprecates_at = $deprecatesAt
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.338.0' -Headers $script:headers
            $status = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.338.0' -Now $script:now -LeadDays 14

            $effectiveCooldown = if ($status.overrideCooldown) { 0 } else { 3 }
            $effectiveMajorCooldown = if ($status.overrideCooldown) { 0 } else { 7 }
            $candidates = Get-RunnerAdoptionCandidates $releases '2.338.0' $script:now $effectiveCooldown $effectiveMajorCooldown

            @($candidates.held).Count | Should -Be 0
            @($candidates.eligible | ForEach-Object { $_.tag_name }) | Should -Contain 'v2.339.1'
            @($candidates.eligible | ForEach-Object { $_.tag_name }) | Should -Contain 'v3.0.0'
        }
    }

    Context 'Far-future deprecation (beyond lead window)' {
        It 'returns an advisory notice without hardFail or cooldown override when deprecation exceeds 14 days' {
            $deprecatesAt = $script:now.AddDays(14).AddSeconds(1).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.338.0'
                    registration_deprecates_at = $null
                    runtime_deprecates_at = $deprecatesAt
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.338.0' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.338.0' -Now $script:now -LeadDays 14

            $result.available | Should -BeTrue
            $result.status | Should -Be 'advisory'
            $result.overrideCooldown | Should -BeFalse
            $result.driftEntry | Should -BeNullOrEmpty
            $result.advisory | Should -Not -BeNullOrEmpty
            $result.advisory | Should -Match '2\.338\.0'
            $result.advisory | Should -Match '14-day'
        }
    }

    Context 'Already-deprecated runner version' {
        It 'emits a critical hardFail drift entry with elapsed ageDays when deprecation has passed' {
            $deprecatesAt = $script:now.AddDays(-10).ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.335.0'
                    registration_deprecates_at = $null
                    runtime_deprecates_at = $deprecatesAt
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.335.0' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.335.0' -Now $script:now -LeadDays 14

            $result.status | Should -Be 'deprecated'
            $result.overrideCooldown | Should -BeTrue
            $result.daysRemaining | Should -Be -10
            $result.driftEntry | Should -Not -BeNullOrEmpty
            $result.driftEntry.dependency | Should -Be 'actions-runner-deprecation'
            $result.driftEntry.pinned | Should -Be '2.335.0'
            $result.driftEntry.critical | Should -BeTrue
            $result.driftEntry.hardFail | Should -BeTrue
            $result.driftEntry.ageDays | Should -Be 10
            $result.driftEntry.latest | Should -Match 'deprecated'
        }

        It 'treats an exact deprecation timestamp equal to now as deprecated' {
            $deprecatesAt = $script:now.ToUniversalTime().ToString('yyyy-MM-ddTHH:mm:ssZ')
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.335.0'
                    registration_deprecates_at = $deprecatesAt
                    runtime_deprecates_at = $null
                }
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.335.0' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.335.0' -Now $script:now -LeadDays 14

            $result.status | Should -Be 'deprecated'
            $result.overrideCooldown | Should -BeTrue
            $result.driftEntry.critical | Should -BeTrue
            $result.driftEntry.hardFail | Should -BeTrue
            $result.driftEntry.ageDays | Should -Be 0
        }
    }

    Context 'Transient API errors and fail-closed validation' {
        It 'degrades gracefully with a clear diagnostic on HTTP 503' {
            Mock Invoke-RestMethod {
                throw (New-HttpResponseError -StatusCode ([System.Net.HttpStatusCode]::ServiceUnavailable) -Message '503 Service Unavailable')
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.339.1' -Now $script:now -LeadDays 14

            $result.available | Should -BeFalse
            $result.status | Should -Be 'unavailable'
            $result.overrideCooldown | Should -BeFalse
            $result.driftEntry | Should -BeNullOrEmpty
            $result.diagnostic | Should -Match '503'
            $result.diagnostic | Should -Match '2\.339\.1'
            $result.diagnostic | Should -Not -Match 'test-token-value'
        }

        It 'degrades gracefully with a clear diagnostic on HTTP 429 rate limit' {
            Mock Invoke-RestMethod {
                throw (New-HttpResponseError -StatusCode ([System.Net.HttpStatusCode]::TooManyRequests) -Message '429 Too Many Requests' -Headers @{ 'Retry-After' = '60' })
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.339.1' -Now $script:now -LeadDays 14

            $result.available | Should -BeFalse
            $result.status | Should -Be 'unavailable'
            $result.driftEntry | Should -BeNullOrEmpty
            $result.diagnostic | Should -Match '429'
        }

        It 'degrades gracefully with a clear diagnostic on HTTP 403 rate limit' {
            Mock Invoke-RestMethod {
                throw (New-HttpResponseError -StatusCode ([System.Net.HttpStatusCode]::Forbidden) -Message 'API rate limit exceeded' -Headers @{ 'X-RateLimit-Remaining' = '0' })
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.339.1' -Now $script:now -LeadDays 14

            $result.available | Should -BeFalse
            $result.status | Should -Be 'unavailable'
            $result.diagnostic | Should -Match '403'
        }

        It 'degrades gracefully on network transport failure' {
            Mock Invoke-RestMethod {
                throw [System.Net.Http.HttpRequestException]::new('Connection reset by peer')
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.339.1' -Now $script:now -LeadDays 14

            $result.available | Should -BeFalse
            $result.status | Should -Be 'unavailable'
            $result.diagnostic | Should -Match 'Connection reset by peer'
        }

        It 'throws on non-transient HTTP 404 instead of masking an invalid endpoint' {
            Mock Invoke-RestMethod {
                throw (New-HttpResponseError -StatusCode ([System.Net.HttpStatusCode]::NotFound) -Message '404 Not Found')
            }

            { Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers } | Should -Throw '*404*'
        }

        It 'degrades gracefully with an actionable diagnostic on HTTP 403 integration permission error' {
            Mock Invoke-RestMethod {
                throw (New-HttpResponseError -StatusCode ([System.Net.HttpStatusCode]::Forbidden) -Message 'Resource not accessible by integration')
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.339.1' -Now $script:now -LeadDays 14

            $result.available | Should -BeFalse
            $result.status | Should -Be 'unavailable'
            $result.overrideCooldown | Should -BeFalse
            $result.driftEntry | Should -BeNullOrEmpty
            $result.diagnostic | Should -Match '403'
            $result.diagnostic | Should -Match 'administration:read'
            $result.diagnostic | Should -Not -Match 'test-token-value'
        }

        It 'degrades gracefully with an actionable diagnostic on HTTP 401 unauthorized' {
            Mock Invoke-RestMethod {
                throw (New-HttpResponseError -StatusCode ([System.Net.HttpStatusCode]::Unauthorized) -Message 'Bad credentials')
            }

            $deprecation = Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.339.1' -Headers $script:headers
            $result = Resolve-RunnerDeprecationStatus -Deprecation $deprecation -PinnedVersion '2.339.1' -Now $script:now -LeadDays 14

            $result.available | Should -BeFalse
            $result.status | Should -Be 'unavailable'
            $result.overrideCooldown | Should -BeFalse
            $result.driftEntry | Should -BeNullOrEmpty
            $result.diagnostic | Should -Match '401'
            $result.diagnostic | Should -Match 'administration:read'
        }

        It 'throws on a malformed non-null deprecation timestamp instead of masking it' {
            Mock Invoke-RestMethod {
                [pscustomobject]@{
                    runner_version = '2.338.0'
                    registration_deprecates_at = $null
                    runtime_deprecates_at = 'not-a-valid-date'
                }
            }

            { Get-RunnerVersionDeprecation -Repository $script:repo -Version '2.338.0' -Headers $script:headers } | Should -Throw '*runtime_deprecates_at*'
        }
    }
}
