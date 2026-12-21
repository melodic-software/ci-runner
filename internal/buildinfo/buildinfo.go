// Package buildinfo contains release metadata injected by the immutable build.
package buildinfo

// Version is overridden by release builds with:
//
//	-X github.com/melodic-software/ci-runner/internal/buildinfo.Version=<version>
var Version = "dev"

// SourceRepository is the expected owner/repository recorded in compatibility
// manifests, overridable with:
//
//	-X github.com/melodic-software/ci-runner/internal/buildinfo.SourceRepository=<owner/repo>
var SourceRepository = "melodic-software/ci-runner"

// GitHubServerURL is the expected GitHub web origin for controller provenance
// attestations in compatibility manifests, overridable with:
//
//	-X github.com/melodic-software/ci-runner/internal/buildinfo.GitHubServerURL=<https://host>
var GitHubServerURL = "https://github.com"
