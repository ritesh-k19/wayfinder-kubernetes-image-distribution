<#
.SYNOPSIS
    Reproducible runner for the Wayfinder Phase 4 dynamic adaptation experiment.

.DESCRIPTION
    Performs every step without manual intervention:
      1. verify prerequisites
      2. verify or generate the test image
      3. build the experiment binary
      4. run all scenarios with real HTTP transfers
      5. verify the machine-readable results
      6. generate the charts from those results
      7. clean up temporary experiment state

    Host networking is never modified. The packet-loss scenario uses a clearly
    labeled simulated scorer input. Real tc/netem injection is a separate,
    explicit operation (see docs/networking-experiments.md).

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts/run-dynamic-experiment.ps1

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts/run-dynamic-experiment.ps1 `
        -Peers 4 -Requests 5 -Concurrency 2 -ImageSizeMB 10
#>
[CmdletBinding()]
param(
    [string]$Image = "test-image.bin",
    [int]$ImageSizeMB = 10,
    [switch]$RegenerateImage,
    [int]$Peers = 3,
    [int]$Requests = 3,
    [int]$Concurrency = 2,
    [string]$TelemetryInterval = "100ms",
    [string]$ScenarioDuration = "200ms",
    [int]$CpuLoadWorkers = 2,
    [double]$PacketLossPercent = 15,
    [long]$BandwidthBytesPerSecond = 2097152,
    [string]$DegradedLatency = "150ms",
    [string]$InitialLatencyBase = "2ms",
    [string]$InitialLatencyStep = "8ms",
    [double]$DegradedCpuPercent = 90,
    [double]$DegradedMemoryPercent = 85,
    [ValidateSet("simulated", "tc-netem")]
    [string]$NetworkMode = "simulated",
    [string]$Config = "config.example.json",
    [string]$ExperimentId = "dynamic-local",
    [long]$Seed = 1,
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
        param(
            [string]$FilePath,
            [string[]]$Arguments,
            [string]$ErrorMessage
        )
        & $FilePath @Arguments
        if ($LASTEXITCODE -ne 0) {
            throw "$ErrorMessage (exit code $LASTEXITCODE)"
        }
    }

    Write-Step "1/7 verifying prerequisites"
    if (-not (Get-Command go -ErrorAction SilentlyContinue)) {
        throw "go is required"
    }
    Invoke-Checked go @("version") "go is not usable"

    if (-not (Get-Command $Python -ErrorAction SilentlyContinue)) {
        throw "$Python is required for chart generation"
    }
    $matplotlibCheck = & $Python -c "import importlib.util,sys; sys.exit(0 if importlib.util.find_spec('matplotlib') else 1)"
    if ($LASTEXITCODE -ne 0) {
        throw "matplotlib is required for chart generation (pip install matplotlib)"
    }
    if ($NetworkMode -eq "tc-netem") {
        Write-Host "note: -NetworkMode tc-netem never applies host impairment automatically."
    }

    Write-Step "2/7 verifying test image"
    if ($RegenerateImage -and (Test-Path $Image)) {
        Remove-Item -Force $Image
    }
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
    $imageHash = (Get-FileHash -Algorithm SHA256 $Image).Hash
    Write-Host "sha256: $($imageHash.ToLower())"
    Write-Host "bytes:  $($imageInfo.Length)"

    $binaryDir = Join-Path ([System.IO.Path]::GetTempPath()) ("wayfinder-dyn-" + [System.Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $binaryDir -Force | Out-Null
    $binary = Join-Path $binaryDir "wayfinder-dynamic-experiment.exe"
    try {
        Write-Step "3/7 building the experiment binary"
        Invoke-Checked go @("build", "-o", $binary, "./cmd/wayfinder-dynamic-experiment") "build failed"

        Write-Step "4/7 running the dynamic adaptation experiment"
        New-Item -ItemType Directory -Path $OutputDir -Force | Out-Null
        $experimentArgs = @(
            "-experiment-id", $ExperimentId,
            "-image", $Image,
            "-config", $Config,
            "-peers", "$Peers",
            "-requests", "$Requests",
            "-concurrency", "$Concurrency",
            "-telemetry-interval", $TelemetryInterval,
            "-scenario-duration", $ScenarioDuration,
            "-cpu-load-workers", "$CpuLoadWorkers",
            "-packet-loss-percent", "$PacketLossPercent",
            "-bandwidth-bytes-per-second", "$BandwidthBytesPerSecond",
            "-degraded-latency", $DegradedLatency,
            "-initial-latency-base", $InitialLatencyBase,
            "-initial-latency-step", $InitialLatencyStep,
            "-degraded-cpu-percent", "$DegradedCpuPercent",
            "-degraded-memory-percent", "$DegradedMemoryPercent",
            "-network-mode", $NetworkMode,
            "-seed", "$Seed",
            "-json", (Join-Path $OutputDir "dynamic-experiment.json"),
            "-csv", (Join-Path $OutputDir "dynamic-experiment.csv")
        )
        Invoke-Checked $binary $experimentArgs "dynamic experiment failed"

        Write-Step "5/7 verifying machine-readable results"
        $jsonPath = Join-Path $OutputDir "dynamic-experiment.json"
        $csvPath = Join-Path $OutputDir "dynamic-experiment.csv"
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
assert report["records"], "JSON report contains no decision records"
assert rows, "CSV report contains no decision rows"
assert len(rows) == len(report["records"]), "row count mismatch between JSON and CSV"
scenarios = sorted({r["scenario"] for r in rows})
print(f"experiment_id : {report['experiment_id']}")
print(f"image_bytes   : {report['image_size_bytes']}")
print(f"image_sha256  : {report['image_sha256']}")
print(f"decisions     : {len(rows)}")
print(f"scenarios     : {', '.join(scenarios)}")
for condition in report.get("conditions", []):
    state = "executed" if condition.get("executed") else "not-executed"
    print(f"condition     : {condition.get('name')} [{condition.get('type')}] {state}")
'@
        $verifyScript | & $Python - $jsonPath $csvPath
        if ($LASTEXITCODE -ne 0) { throw "result verification failed" }

        Write-Step "6/7 generating charts from the generated results"
        Invoke-Checked $Python @(
            (Join-Path $PSScriptRoot "plot-experiment-results.py"),
            "--json", $jsonPath,
            "--csv", $csvPath,
            "--outdir", $PlotDir
        ) "chart generation failed"

        Write-Step "7/7 done"
        Write-Host "JSON results : $jsonPath"
        Write-Host "CSV results  : $csvPath"
        Write-Host "charts       : $PlotDir"
        Write-Host ""
        Write-Host "Interpretation: read $PlotDir/summary.md and the README section"
        Write-Host "'Phase 4: dynamic adaptation experiment' before drawing conclusions."
    }
    finally {
        # 7. Clean up temporary experiment state.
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
