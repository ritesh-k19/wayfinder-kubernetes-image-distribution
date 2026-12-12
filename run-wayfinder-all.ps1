[CmdletBinding()]
param(
    [switch]$SkipRegistrySetup,
    [switch]$SkipFailureFallback
)

$ErrorActionPreference = "Stop"
$Root = $PSScriptRoot
Set-Location $Root

function Step([string]$Message) {
    Write-Host "`n==========================================================" -ForegroundColor Cyan
    Write-Host " $Message" -ForegroundColor Cyan
    Write-Host "==========================================================" -ForegroundColor Cyan
}

function Require-Command([string]$Name) {
    if (-not (Get-Command $Name -ErrorAction SilentlyContinue)) {
        throw "Required command '$Name' was not found in PATH."
    }
}

function Run-Script([string]$Path, [string]$Description) {
    if (-not (Test-Path $Path)) {
        throw "Required project script not found: $Path"
    }

    Write-Host "`n> powershell -ExecutionPolicy Bypass -File `"$Path`"" -ForegroundColor DarkGray
    $output = @(& powershell -NoProfile -ExecutionPolicy Bypass -File $Path 2>&1)
    $exitCode = $LASTEXITCODE

    foreach ($line in $output) {
        Write-Host $line
    }

    if ($exitCode -ne 0) {
        throw "$Description failed with exit code $exitCode."
    }

    # The project's demo scripts may print PASS/FAIL while returning exit code 0.
    $joined = ($output | ForEach-Object { "$_" }) -join "`n"
    if ($joined -match '(?im)^\s*(FAIL|FAILED)\s*:' -or
        $joined -match '(?im)^\s*===.*\bFAIL(?:ED)?\b') {
        throw "$Description reported a FAIL verdict. Review the output above."
    }

    return $joined
}

try {
    Step "1. Checking required commands and Kubernetes context"
    Require-Command "kubectl"
    Require-Command "powershell"

    kubectl version --client
    kubectl config current-context
    if ($LASTEXITCODE -ne 0) {
        throw "kubectl cannot read the current Kubernetes context."
    }

    $nodes = @(kubectl get nodes -o json | ConvertFrom-Json)
    if ($LASTEXITCODE -ne 0 -or @($nodes.items).Count -lt 3) {
        throw "Could not find the expected three-node Kubernetes cluster."
    }

    Write-Host "`nCluster nodes:"
    kubectl get nodes -o wide

    Step "2. Waiting for all Wayfinder agents"
    kubectl -n wayfinder rollout status daemonset/wayfinder-agent --timeout=180s
    if ($LASTEXITCODE -ne 0) {
        kubectl get pods -n wayfinder -o wide
        throw "Wayfinder DaemonSet did not become ready."
    }

    $podJson = kubectl get pods -n wayfinder -o json | ConvertFrom-Json
    if ($LASTEXITCODE -ne 0) {
        throw "Could not read Wayfinder pod status."
    }

    $agentPods = @($podJson.items)
    if ($agentPods.Count -ne 3) {
        kubectl get pods -n wayfinder -o wide
        throw "Expected 3 Wayfinder agent pods, found $($agentPods.Count)."
    }

    $notReady = @($agentPods | Where-Object {
        $_.status.phase -ne "Running" -or
        @($_.status.containerStatuses | Where-Object { -not $_.ready }).Count -gt 0
    })

    kubectl get pods -n wayfinder -o wide
    kubectl get daemonset -n wayfinder

    if ($notReady.Count -gt 0) {
        kubectl describe pods -n wayfinder
        throw "One or more Wayfinder agents are not Ready."
    }
    Write-Host "All three Wayfinder agents are Ready." -ForegroundColor Green

    Step "3. Showing recent agent logs"
    $agentNames = @($agentPods | ForEach-Object { $_.metadata.name })
    foreach ($podName in $agentNames) {
        Write-Host "`n--- $podName (last 40 lines) ---" -ForegroundColor Yellow
        kubectl logs -n wayfinder $podName --all-containers=true --tail=40
    }

    if (-not $SkipRegistrySetup) {
        Step "4. Preparing the local registry for the demos"
        Run-Script "scripts/setup-kind-registry.ps1" "Local registry setup"
    } else {
        Step "4. Skipping local registry setup (requested)"
    }

    Step "5. Configuring containerd on the Kind nodes"
    Run-Script "scripts/configure-wayfinder-containerd.ps1" "Containerd configuration"

    Step "6. Running the peer-to-peer image distribution demo"
    $peerOutput = Run-Script "scripts/demo-peer-distribution.ps1" "Peer distribution demo"
    if ($peerOutput -notmatch '(?im)\bPASS\b') {
        throw "Peer distribution demo did not print a PASS verdict. Check the demo output."
    }

    if (-not $SkipFailureFallback) {
        Step "7. Running peer-failure and upstream-fallback demo"
        $fallbackOutput = Run-Script "scripts/demo-failure-fallback.ps1" "Failure/fallback demo"
        if ($fallbackOutput -notmatch '(?im)\bPASS\b') {
            Write-Warning "The failure/fallback script completed but no PASS word was detected. Review its output carefully."
        }
    } else {
        Step "7. Skipping failure/fallback demo (requested)"
    }

    Step "8. Final status and evidence"
    kubectl get pods -n wayfinder -o wide
    kubectl get pods -n wayfinder-e2e -o wide 2>$null
    Write-Host "`nRecent Wayfinder agent logs:" -ForegroundColor Yellow
    foreach ($podName in $agentNames) {
        Write-Host "`n--- $podName ---" -ForegroundColor DarkYellow
        kubectl logs -n wayfinder $podName --all-containers=true --tail=80
    }

    Step "COMPLETED"
    Write-Host "The automated Wayfinder checks and requested demos have finished." -ForegroundColor Green
    Write-Host "Review each demo's PASS/FAIL verdict above; a running DaemonSet alone does not prove peer image distribution."
}
catch {
    Write-Host "`nSCRIPT STOPPED: $($_.Exception.Message)" -ForegroundColor Red
    Write-Host "`nDiagnostics:" -ForegroundColor Yellow
    kubectl get nodes -o wide 2>$null
    kubectl get pods -A -o wide 2>$null
    kubectl get events -n wayfinder --sort-by=.lastTimestamp 2>$null | Select-Object -Last 25
    exit 1
}
