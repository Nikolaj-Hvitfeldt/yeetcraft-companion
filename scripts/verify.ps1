# Runs the companion checks (gofmt, go test, go vet) and exits non-zero on
# the first failure. $ErrorActionPreference does not stop on a native
# command's exit code in Windows PowerShell 5.1, so each call checks
# $LASTEXITCODE explicitly.
$ErrorActionPreference = "Stop"

function Assert-NativeSuccess([string]$Step) {
    if ($LASTEXITCODE -ne 0) {
        Write-Host "$Step failed (exit code $LASTEXITCODE)."
        exit $LASTEXITCODE
    }
}

Write-Host "Checking formatting..."
$unformatted = gofmt -l .
Assert-NativeSuccess "gofmt"
if ($unformatted) {
    Write-Host "The following files require gofmt:"
    $unformatted | ForEach-Object { Write-Host "  $_" }
    exit 1
}

Write-Host "Running tests..."
go test ./...
Assert-NativeSuccess "go test"

Write-Host "Running go vet..."
go vet ./...
Assert-NativeSuccess "go vet"

Write-Host "Verification passed."
