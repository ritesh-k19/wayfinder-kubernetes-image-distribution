<#
.SYNOPSIS
    Reproducible runner for the Wayfinder Phase 5 controlled benchmark.

.DESCRIPTION
    Performs every step without manual intervention:
      1. verify prerequisites
      2. verify or generate the test image
      3. build the benchmark binary
      4. initialize peers and run every scenario for every strategy
      5. verify the machine-readable results
      6. generate the comparison charts from those results
      7. clean up temporary build state

    Host networking is never modified. The packet-loss scenario uses a clearly
    labeled simulated scorer input. Real tc/netem injection stays a separate,
    explicit operation (see docs/networking-experiments.md).

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts/run-benchmark.ps1

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts/run-benchmark.ps1 `
        -Peers 3 -Requests 50 -Concurrency 4 -ImageSizeMB 10
#>
[CmdletBinding()]
param(
    [string]$Image = "test-image.bin",
    [int]$ImageSizeMB = 10,
    [switch]$RegenerateImage,
    [int]$Peers = 3,
    [int]$Requests = 20,
    [int]$Concurrency = 2,
    [string]$Strategies = "baseline-first,wayfinder",
    [string]$Scenarios = "",
    [string]$SettleDelay = "150ms",
    [long]$Seed = 1,
    [string]$DegradedLatency = "80ms",
    [long]$DegradedBandwidth = 524288,
    [double]$DegradedPacketLoss = 10,
    [int]$DegradedPeer = 0,
    [int]$OverloadedPeer = 0,
    [int]$FailurePeer = 0,
    [ValidateSet("simulated", "tc-netem")]
    [string]$NetworkMode = "simulated",
    [string]$Config = "config.example.json",
    [string]$ExperimentId = "benchmark-local",
    [string]$OutputDir = "results",
    [string]$PlotDir = "results/plots",
    [switch]$KeepBinary,
    [string]$Python = "python"
)

$ErrorActionPreference = "Stop"

$RepoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $RepoRoot
try {
    function Write-Step($message) {
        Write-Host ""
        Write-Host "=== $message ===" -ForegroundColor Cyan
    }

    function Invoke-Checked {
        param([string]$FilePath, [string[]]$Arguments, [string]$ErrorMessage)
        & $FilePath @Arguments
        if ($LASTEXITCODE -ne 0) {
            throw "$ErrorMessage (exit code $LASTEXITCODE)"
        }
    }

    Write-Step "1/7 verifying prerequisites"
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) { throw "go is required" }
    Invoke-Checked go @("version") "go is not usable"

    $resolvedPython = $null
    foreach ($candidate in @($Python, "python3", "py")) {
        if ($resolvedPython) { break }
        if (Get-Command $candidate -ErrorAction SilentlyContinue) {
            & $candidate -c "import importlib.util,sys; sys.exit(0 if importlib.util.find_spec('matplotlib') else 1)"
            if ($LASTEXITCODE -eq 0) { $resolvedPython = $candidate }
        }
    }
    if (-not $resolvedPython) {
        throw "a python interpreter with matplotlib is required (pip install matplotlib)"
    }
    Write-Host "python: $resolvedPython"
    if ($NetworkMode -eq "tc-netem") {
        Write-Host "note: -NetworkMode tc-netem never applies host impairment automatically."
    }

    Write-Step "2/7 verifying test image"
    if ($RegenerateImage -and (Test-Path $Image)) { Remove-Item -Force $Image }
    if (-not (Test-Path $Image)) {
        Write-Host "generating $ImageSizeMB MiB test image at $Image"
        & (Join-Path $PSScriptRoot "generate-test-image.ps1") -Output $Image -SizeMB $ImageSizeMB | Out-Null
    }
    else {
        Write-Host "reusing existing image: $Image"
    }
    if (-not (Test-Path $Image)) { throw "test image was not created: $Image" }
    $imageInfo = Get-Item $Image
    if ($imageInfo.Length -le 0) { throw "test image is empty: $Image" }
    Write-Host "sha256: $((Get-FileHash -Algorithm SHA256 $Image).Hash.ToLower())"
    Write-Host "bytes:  $($imageInfo.Length)"

    $binaryDir = Join-Path ([System.IO.Path]::GetTempPath()) ("wayfinder-bench-" + [System.Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $binaryDir -Force | Out-Null
    $binary = Join-Path $binaryDir "wayfinder-benchmark.exe"
    try {
        Write-Step "3/7 building the benchmark binary"
        Invoke-Checked go @("build", "-o", $binary, "./cmd/wayfinder-benchmark") "build failed"

        Write-Step "4/7 running the controlled benchmark"
        New-Item -ItemType Directory -Path $OutputDir -Force | Out-Null
        $benchmarkArgs = @(
            "-experiment-id", $ExperimentId,
            "-image", $Image,
            "-config", $Config,
            "-peers", "$Peers",
            "-requests", "$Requests",
            "-concurrency", "$Concurrency",
            "-strategies", $Strategies,
            "-settle-delay", $SettleDelay,
            "-seed", "$Seed",
            "-degraded-latency", $DegradedLatency,
            "-degraded-bandwidth-bytes-per-second", "$DegradedBandwidth",
            "-degraded-packet-loss-percent", "$DegradedPacketLoss",
            "-degraded-peer", "$DegradedPeer",
            "-overloaded-peer", "$OverloadedPeer",
            "-failure-peer", "$FailurePeer",
            "-network-mode", $NetworkMode,
            "-json", (Join-Path $OutputDir "benchmark.json"),
            "-csv", (Join-Path $OutputDir "benchmark.csv")
        )
        if ($Scenarios) { $benchmarkArgs += @("-scenarios", $Scenarios) }
        Invoke-Checked $binary $benchmarkArgs "benchmark failed"

        Write-Step "5/7 verifying machine-readable results"
        $jsonPath = Join-Path $OutputDir "benchmark.json"
        $csvPath = Join-Path $OutputDir "benchmark.csv"
        foreach ($path in @($jsonPath, $csvPath)) {
            if (-not (Test-Path $path)) { throw "missing results file: $path" }
            if ((Get-Item $path).Length -le 0) { throw "empty results file: $path" }
        }
        $verifyScript = @'
import csv, json, sys
json_path, csv_path = sys.argv[1], sys.argv[2]
with open(json_path, encoding="utf-8") as handle:
    report = json.load(handle)
with open(csv_path, encoding="utf-8", newline="") as handle:
    rows = list(csv.DictReader(handle))
scenarios = report.get("scenarios") or []
executed = [s for s in scenarios if s.get("executed")]
skipped = [s for s in scenarios if not s.get("executed")]
assert executed, "no scenario was executed"
assert rows, "CSV report contains no decision rows"
print(f"experiment_id : {report['experiment_id']}")
print(f"image_bytes   : {report['image_size_bytes']}")
print(f"image_sha256  : {report['image_sha256']}")
print(f"rows          : {len(rows)}")
print(f"scenarios run : {len(executed)}")
for scenario in executed:
    for entry in scenario.get("strategies") or []:
        print(
            "  {name:<18} {strategy:<15} avg={avg:9.2f}ms p95={p95:9.2f}ms "
            "fail={fail:.1f}% fb={fb:.1f}%".format(
                name=scenario["name"],
                strategy=entry["strategy"],
                avg=entry.get("average_transfer_ms", 0.0),
                p95=entry.get("p95_transfer_ms", 0.0),
                fail=100.0 * float(entry.get("failure_rate", 0.0)),
                fb=100.0 * float(entry.get("fallback_rate", 0.0)),
            )
        )
for scenario in skipped:
    print(f"  {scenario['name']:<18} NOT EXECUTED: {scenario.get('skip_reason', '')}")
'@
        $verifyScript | & $resolvedPython - $jsonPath $csvPath
        if ($LASTEXITCODE -ne 0) { throw "result verification failed" }

        Write-Step "6/7 generating charts from the generated results"
        Invoke-Checked $resolvedPython @(
            (Join-Path $PSScriptRoot "plot-benchmark-results.py"),
            "--json", $jsonPath,
            "--csv", $csvPath,
            "--outdir", $PlotDir
        ) "chart generation failed"

        Write-Step "7/7 done"
        Write-Host "JSON results : $jsonPath"
        Write-Host "CSV results  : $csvPath"
        Write-Host "charts       : $PlotDir"
        Write-Host ""
        Write-Host "Interpretation: read docs/benchmark.md and $PlotDir/benchmark-summary.md."
        Write-Host "Benchmark numbers are only comparable between runs with identical"
        Write-Host "parameters and an identical environment block in the report."
    }
    finally {
        if ($KeepBinary) {
            Write-Host "keeping binary: $binary"
        }
        else {
            Remove-Item -Recurse -Force $binaryDir -ErrorAction SilentlyContinue
        }
    }
}
finally {
    Pop-Location
}
