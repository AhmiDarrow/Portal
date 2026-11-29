<#
.SYNOPSIS
Builds Portal's RemedyUI dashboard (crates/web-app) into a page Portal serves at /next/.

.DESCRIPTION
Runs `cargo remedy package --target web` for crates/web-app, using cargo-remedy from the
RemedyUI checkout beside this repo. The page (index.html, app.js, app_bg.wasm, manifest,
icons, service worker) lands in target\remedy\web\portal-web, which portal.exe serves at
/next/ when run from this checkout; an installed Portal serves its web-next folder instead
(or whatever PORTAL_WEB_NEXT_DIST names).

Needs the wasm32-unknown-unknown target and the wasm-bindgen CLI of the version Cargo.lock
has (cargo remedy says which when they are missing).

.PARAMETER Out
Where the page goes, instead of target\remedy\web\portal-web.

.PARAMETER Dev
A debug build: quicker to make, larger and slower.

.PARAMETER WebGlWorker
Packages the dedicated WebGL compositor and compiles the browser build with Wasm SIMD.
Requires a RemedyUI checkout with WebGL worker support.

.PARAMETER ReleaseDashboard
Compiles with Wasm SIMD and marks the package for Portal's default dashboard route.

.PARAMETER PortableCodecs
Directory containing the locally built portable decoder assets. The browser app
uses the bundled decoder for HLS in a build made with this option.

.PARAMETER RemedyUI
The checkout to build cargo-remedy from (default: ..\RemedyUI beside Portal).
Portal's engine dependencies resolve separately through the Cargo manifests.

.PARAMETER Jobs
Parallel compile jobs (default 2, to keep the PC responsive).
#>
param(
    [string]$Out = "",
    [switch]$Dev,
    [switch]$WebGlWorker,
    [switch]$ReleaseDashboard,
    [string]$PortableCodecs = "",
    [string]$RemedyUI = "",
    [int]$Jobs = 2
)
$ErrorActionPreference = "Stop"

$repo = Resolve-Path (Join-Path $PSScriptRoot "..")
if (-not $RemedyUI) { $RemedyUI = Join-Path (Split-Path $repo -Parent) "RemedyUI" }
$RemedyUI = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($RemedyUI)
$tool = Join-Path $RemedyUI "crates\cargo-remedy\Cargo.toml"
if (-not (Test-Path $tool)) { throw "cargo-remedy not found at $tool (pass -RemedyUI <checkout>)" }

$remedyArgs = @("remedy", "package", "--target", "web")
if ($Dev) { $remedyArgs += "--dev" }
if ($WebGlWorker) { $remedyArgs += "--webgl-worker" }
if ($PortableCodecs) {
    $PortableCodecs = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($PortableCodecs)
    $remedyArgs += @("--portable-codecs", $PortableCodecs, "--features", "portable-codecs")
}
if ($Out) {
    $Out = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Out)
    $remedyArgs += @("--out", $Out)
}

$previousIncremental = $env:CARGO_INCREMENTAL
$previousBuildJobs = $env:CARGO_BUILD_JOBS
$previousWasmFlags = $env:CARGO_TARGET_WASM32_UNKNOWN_UNKNOWN_RUSTFLAGS
Push-Location (Join-Path $repo "crates\web-app")
try {
    $env:CARGO_INCREMENTAL = "0"
    $env:CARGO_BUILD_JOBS = "$Jobs"
    if ($WebGlWorker -or $ReleaseDashboard -or $PortableCodecs) {
        $env:CARGO_TARGET_WASM32_UNKNOWN_UNKNOWN_RUSTFLAGS = "$previousWasmFlags -Ctarget-feature=+simd128".Trim()
    }
    # cargo-remedy itself builds into this repo's target folder, leaving the RemedyUI
    # checkout untouched.
    & cargo run --quiet --release -j $Jobs --manifest-path $tool --bin cargo-remedy --target-dir (Join-Path $repo "target\cargo-remedy") -- @remedyArgs
    if ($LASTEXITCODE -ne 0) { throw "cargo remedy package failed ($LASTEXITCODE)" }
} finally {
    $env:CARGO_INCREMENTAL = $previousIncremental
    $env:CARGO_BUILD_JOBS = $previousBuildJobs
    $env:CARGO_TARGET_WASM32_UNKNOWN_UNKNOWN_RUSTFLAGS = $previousWasmFlags
    Pop-Location
}

$page = if ($Out) { $Out } else { Join-Path $repo "target\remedy\web\portal-web" }
if ($ReleaseDashboard) {
    Set-Content -LiteralPath (Join-Path $page "portal-dashboard.release") -Value "Portal"
}
Write-Host "Portal's RemedyUI page: $page (served at /next/)"
