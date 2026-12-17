Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

./scripts/New-CompatibilityManifest.ps1 `
    -ReleaseVersion $env:RELEASE_VERSION `
    -SourceRepository $env:SOURCE_REPOSITORY `
    -SourceSha $env:SOURCE_SHA `
    -ControllerArchive $env:CONTROLLER_ARCHIVE `
    -WorkerImage $env:WORKER_IMAGE `
    -WorkerDigest $env:WORKER_DIGEST `
    -ControllerSbom $env:CONTROLLER_SBOM `
    -ControllerProvenance $env:CONTROLLER_PROVENANCE `
    -WorkerSbom "oci://$env:WORKER_IMAGE@$env:WORKER_DIGEST#sbom" `
    -WorkerProvenance "oci://$env:WORKER_IMAGE@$env:WORKER_DIGEST#provenance" `
    -OutputPath 'dist/compatibility.json'
