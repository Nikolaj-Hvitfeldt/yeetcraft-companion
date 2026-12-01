# Builds the Yeetcraft Companion desktop app for windows/amd64: the Wails
# executable and (unless -SkipInstaller) the NSIS installer, then writes
# SHA256SUMS.txt next to them in cmd/yeetcraft-companion-desktop/build/bin.
#
# Requirements: Go (go.mod version), Node.js/npm (no npm packages are
# installed: the frontend has no dependencies), the Wails CLI at the version
# pinned in go.mod, and NSIS (makensis on PATH) for the installer.
#
# Determinism: the version comes from wails.json (info.productVersion), the
# commit from Git, and the binary is built with -trimpath and an empty build
# ID, so the same commit and toolchain give a byte-identical executable. The
# NSIS installer embeds file times and is not byte-reproducible; its checksum
# identifies the published file only.
[CmdletBinding()]
param(
    [switch]$SkipInstaller,
    # Use the Wails CLI at this path instead of `wails` on PATH.
    [string]$Wails = "wails"
)
$ErrorActionPreference = "Stop"

function Assert-NativeSuccess([string]$Step) {
    if ($LASTEXITCODE -ne 0) {
        Write-Host "$Step failed (exit code $LASTEXITCODE)."
        exit $LASTEXITCODE
    }
}

$repo = Split-Path -Parent $PSScriptRoot
$app = Join-Path $repo "cmd\yeetcraft-companion-desktop"
$bin = Join-Path $app "build\bin"

$wailsJson = Get-Content (Join-Path $app "wails.json") -Raw | ConvertFrom-Json
$version = $wailsJson.info.productVersion
if ($version -notmatch '^\d+\.\d+\.\d+$') {
    Write-Host "wails.json info.productVersion must be MAJOR.MINOR.PATCH, got '$version'."
    exit 1
}

$commit = (git -C $repo rev-parse HEAD).Trim()
Assert-NativeSuccess "git rev-parse"
$dirty = git -C $repo status --porcelain
if ($dirty) {
    Write-Host "Warning: the working tree has uncommitted changes; the build is not reproducible from $commit."
    $commit = "$commit-dirty"
}

$pkg = "github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/version"
$ldflags = "-s -w -buildid= -X $pkg.Version=$version -X $pkg.Commit=$commit"

$buildArgs = @("build", "-platform", "windows/amd64", "-clean", "-trimpath", "-ldflags", $ldflags)
if (-not $SkipInstaller) {
    $buildArgs += @("-nsis", "-installscope", "user")
}

Write-Host "Building Yeetcraft Companion $version ($commit)..."
Push-Location $app
try {
    & $Wails @buildArgs
    Assert-NativeSuccess "wails build"
} finally {
    Pop-Location
}

$files = Get-ChildItem $bin -File | Where-Object { $_.Extension -eq ".exe" } | Sort-Object Name
if (-not $files) {
    Write-Host "No executables in $bin."
    exit 1
}
$sums = foreach ($f in $files) {
    $hash = (Get-FileHash -Algorithm SHA256 $f.FullName).Hash.ToLowerInvariant()
    "$hash  $($f.Name)"
}
# LF endings and no BOM, so `sha256sum -c SHA256SUMS.txt` works as well.
[System.IO.File]::WriteAllText((Join-Path $bin "SHA256SUMS.txt"), (($sums -join "`n") + "`n"))

Write-Host ""
Write-Host "Artifacts in $bin"
foreach ($f in $files) {
    Write-Host ("  {0,-55} {1,8:N1} MB" -f $f.Name, ($f.Length / 1MB))
}
Write-Host "  SHA256SUMS.txt"
$sums | ForEach-Object { Write-Host "    $_" }
