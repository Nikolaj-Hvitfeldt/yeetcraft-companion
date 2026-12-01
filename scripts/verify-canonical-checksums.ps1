# Verifies companion recorded checksums against Yeetcraft canonical artifacts.
# Does not copy schemas. No Go/npm runtime dependency.
#
# The canonical contract directory (.../contracts/companion/v1) is found the
# same way internal/contracttest finds it:
#   1. YEETCRAFT_CONTRACT_DIR, if set;
#   2. otherwise a Yeetcraft/ or yeetcraft/ sibling, searched from the companion
#      root upward (so git worktrees nested in the companion repo work).
#
# Exit codes: 0 = verified; 1 = check failed; 2 = contract not found. Pass
# -AllowMissingSibling to turn "contract not found" into a skipped pass (exit
# 0) when only the local checks (recorded file present, no schema copies,
# relative links) are wanted.
param(
    [switch]$AllowMissingSibling
)

$ErrorActionPreference = "Stop"
$CompanionRoot = Split-Path -Parent $PSScriptRoot
$Recorded = Join-Path $CompanionRoot "testdata\contract\v1\CANONICAL_CHECKSUMS.sha256"

function Find-ContractDir {
    $fromEnv = $env:YEETCRAFT_CONTRACT_DIR
    if ($fromEnv -and $fromEnv.Trim()) {
        $dir = $fromEnv.Trim()
        if (-not (Test-Path -LiteralPath $dir -PathType Container)) {
            Write-Error "YEETCRAFT_CONTRACT_DIR does not exist: $dir"
        }
        return (Resolve-Path -LiteralPath $dir).Path
    }
    $current = $CompanionRoot
    while ($current) {
        $parent = Split-Path -Parent $current
        if (-not $parent -or $parent -eq $current) { break }
        foreach ($name in @("Yeetcraft", "yeetcraft")) {
            $candidate = Join-Path $parent "$name\contracts\companion\v1"
            if (Test-Path -LiteralPath $candidate -PathType Container) {
                return (Resolve-Path -LiteralPath $candidate).Path
            }
        }
        $current = $parent
    }
    return $null
}

Write-Host "Recorded checksums: $Recorded"
if (-not (Test-Path $Recorded)) {
    Write-Error "Missing testdata/contract/v1/CANONICAL_CHECKSUMS.sha256"
}

$contractCopies = @(
    Get-ChildItem -Path $CompanionRoot -Recurse -Filter "ingest-batch-*.schema.json" -ErrorAction SilentlyContinue
    Get-ChildItem -Path $CompanionRoot -Recurse -Filter "error.schema.json" -ErrorAction SilentlyContinue
) | Where-Object {
    $_.FullName -notmatch '\\testdata\\contract\\v1\\derived\\' -and
    $_.FullName -notmatch '\\_contract\\'
}

if ($contractCopies.Count -gt 0) {
    Write-Error "Forbidden canonical schema copy in companion repo: $($contractCopies.FullName -join ', ')"
}

$lines = @(Get-Content -LiteralPath $Recorded | Where-Object { $_ -and $_ -notmatch '^#' })
if ($lines.Count -lt 1) {
    Write-Error "Recorded checksum file has no digest lines"
}

$v1 = Find-ContractDir
if ($v1) {
    Write-Host "Canonical contract: $v1"
    $canonicalChecksums = Join-Path $v1 "CHECKSUMS.sha256"
    if (-not (Test-Path $canonicalChecksums)) {
        Write-Error "Canonical contract is missing CHECKSUMS.sha256: $v1"
    }

    $recordedText = [IO.File]::ReadAllText($Recorded).Replace("`r`n", "`n")
    $canonicalText = [IO.File]::ReadAllText($canonicalChecksums).Replace("`r`n", "`n")
    if ($recordedText -ne $canonicalText) {
        Write-Error "CANONICAL_CHECKSUMS.sha256 differs from Yeetcraft CHECKSUMS.sha256. Copy the canonical file after Validate."
    }

    foreach ($line in $lines) {
        if ($line -notmatch '^([0-9a-f]{64})  (.+)$') {
            Write-Error "Malformed checksum line: $line"
        }
        $expected = $Matches[1]
        $rel = $Matches[2] -replace '/', '\'
        $path = Join-Path $v1 $rel
        if (-not (Test-Path $path)) {
            Write-Error "Canonical artifact missing: $rel"
        }
        $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $path).Hash.ToLowerInvariant()
        if ($actual -ne $expected) {
            Write-Error "Checksum drift for $rel (recorded $expected, disk $actual)"
        }
    }
}

function Get-HeadingSlugs([string]$MarkdownPath) {
    $counts = @{}
    $slugs = New-Object "System.Collections.Generic.HashSet[string]"
    foreach ($line in Get-Content -LiteralPath $MarkdownPath -Encoding utf8) {
        if ($line -notmatch '^(#{1,6})\s+(.+)$') { continue }
        $text = $Matches[2].Trim()
        $text = $text -replace '`', ''
        $text = $text -replace '\*\*', ''
        $text = $text.ToLowerInvariant()
        $text = [regex]::Replace($text, '[^\p{L}\p{N} \-]', '')
        $text = [regex]::Replace($text, '\s+', '-')
        $text = $text.Trim('-')
        if (-not $counts.ContainsKey($text)) { $counts[$text] = 0 }
        else {
            $counts[$text]++
            $text = "$text-$($counts[$text])"
        }
        [void]$slugs.Add($text)
    }
    return $slugs
}

# Links into the sibling Yeetcraft repo resolve only when it sits directly
# next to the companion root. Elsewhere (a git worktree, or a contract found
# through YEETCRAFT_CONTRACT_DIR) those links are reported as skipped.
$CompanionParent = Split-Path -Parent $CompanionRoot
$DirectSibling = @("Yeetcraft", "yeetcraft") |
    ForEach-Object { Join-Path $CompanionParent $_ } |
    Where-Object { Test-Path -LiteralPath $_ -PathType Container } |
    Select-Object -First 1
$script:SkippedLinks = 0

function Test-RelativeMarkdownLinks([string]$MarkdownPath) {
    $dir = Split-Path -Parent $MarkdownPath
    $rootPrefix = $CompanionRoot.TrimEnd('\') + '\'
    $content = Get-Content -Raw -Encoding utf8 -LiteralPath $MarkdownPath
    foreach ($match in [regex]::Matches($content, '\[(?:[^\]]+)\]\(([^)]+)\)')) {
        $href = $match.Groups[1].Value.Trim()
        if ($href -match '^(https?:|mailto:|#)') { continue }
        $pathPart = $href
        $frag = $null
        if ($href.Contains("#")) {
            $split = $href.Split("#", 2)
            $pathPart = $split[0]
            $frag = $split[1]
        }
        if ([string]::IsNullOrWhiteSpace($pathPart)) { continue }
        $resolved = [IO.Path]::GetFullPath((Join-Path $dir ($pathPart -replace '/', [IO.Path]::DirectorySeparatorChar)))
        $candidates = @(
            $resolved,
            ($resolved -replace '(?i)\\yeetcraft\\', '\Yeetcraft\'),
            ($resolved -replace '(?i)\\Yeetcraft\\', '\yeetcraft\')
        ) | Select-Object -Unique
        $hit = $candidates | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
        if (-not $hit) {
            $outsideRepo = -not $resolved.StartsWith($rootPrefix, [StringComparison]::OrdinalIgnoreCase)
            $intoYeetcraft = $resolved -match '(?i)\\yeetcraft\\'
            if ($outsideRepo -and $intoYeetcraft -and -not $DirectSibling) {
                $script:SkippedLinks++
                Write-Host "    skipped (no sibling Yeetcraft next to the companion root): $href"
                continue
            }
            Write-Error "Broken relative link in $MarkdownPath : $href"
        }
        if ($frag -and $hit.ToLowerInvariant().EndsWith(".md")) {
            $slugs = Get-HeadingSlugs $hit
            if (-not $slugs.Contains($frag)) {
                Write-Error "Missing heading fragment in $MarkdownPath : $href"
            }
        }
    }
}

Write-Host "Relative links (Validate docs + file maps)..."
@(
    (Join-Path $CompanionRoot "docs\CONTRACT_V1_DERIVED_FIXTURES.md"),
    (Join-Path $CompanionRoot "docs\CONTRACT_V1_WP1_REVIEW.md"),
    (Join-Path $CompanionRoot "docs\PHASE_2_FILE_MAP.md"),
    (Join-Path $CompanionRoot "docs\YEETCRAFT_INTEGRATION.md"),
    (Join-Path $CompanionRoot "testdata\contract\v1\README.md")
) | ForEach-Object {
    Write-Host "  links: $_"
    Test-RelativeMarkdownLinks $_
}
if ($script:SkippedLinks -gt 0) {
    Write-Host "Skipped $($script:SkippedLinks) cross-repository link(s)."
}

if (-not $v1) {
    if ($AllowMissingSibling) {
        Write-Host "verify-canonical-checksums SKIPPED the contract comparison: no canonical contract found (set YEETCRAFT_CONTRACT_DIR or check out Yeetcraft next to the companion). Local checks passed."
        exit 0
    }
    Write-Host "verify-canonical-checksums FAILED: no canonical contract found. Set YEETCRAFT_CONTRACT_DIR to .../contracts/companion/v1, check out Yeetcraft next to the companion, or pass -AllowMissingSibling to run only the local checks."
    exit 2
}

Write-Host "verify-canonical-checksums passed against $v1 ($($lines.Count) artifacts)."
