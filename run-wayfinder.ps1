[CmdletBinding()]
param(
    [switch]$RunDemo,
    [switch]$RecreateCluster
)

$ErrorActionPreference = "Stop"
$Root = $PSScriptRoot
Set-Location $Root

function Step($Message) {
    Write-Host "`n========== $Message ==========" -ForegroundColor Cyan
}
function Need-Command($Name) {
    if (-not (Get-Command $Name -ErrorAction SilentlyContinue)) {
        throw "Required command '$Name' was not found. Install it and reopen PowerShell."
    }
}
function Run($Exe, [string[]]$Args) {
    Write-Host "> $Exe $($Args -join ' ')" -ForegroundColor DarkGray
    & $Exe @Args
    if ($LASTEXITCODE -ne 0) {
        throw "Command failed (exit $LASTEXITCODE): $Exe $($Args -join ' ')"
    }
}

try {
    Step "Checking required tools"
    foreach ($cmd in @("go", "docker", "kind", "kubectl")) { Need-Command $cmd }
    go version
    docker --version
    kind version
    kubectl version --client

    Step "Checking Docker engine"
    docker info | Out-Null
    if ($LASTEXITCODE -ne 0) {
        throw "Docker engine is not running. Start Docker Desktop and ensure it uses Linux containers."
    }

    Step "Downloading Go dependencies"
    Run "go" @("mod", "download")

    Step "Building and testing Go code"
    Run "go" @("build", "./...")
    Run "go" @("test", "./...")
    Run "go" @("vet", "./...")

    Step "Building Wayfinder agent Docker image"
    Run "docker" @("build", "-t", "wayfinder-agent:dev", ".")

    Step "Preparing the Kind cluster"
    $clusters = @(kind get clusters)
    if ($RecreateCluster -and ($clusters -contains "wayfinder")) {
        Write-Host "Deleting existing Kind cluster 'wayfinder'..." -ForegroundColor Yellow
        Run "kind" @("delete", "cluster", "--name", "wayfinder")
        $clusters = @(kind get clusters)
    }
    if (-not ($clusters -contains "wayfinder")) {
        Run "kind" @("create", "cluster", "--name", "wayfinder", "--config", "scripts/kind-config.yaml", "--wait", "120s")
    } else {
        Write-Host "Using existing Kind cluster 'wayfinder'."
    }

    Run "kubectl" @("config", "use-context", "kind-wayfinder")

    if ($RunDemo) {
        Step "Preparing the local OCI registry for the end-to-end demos"
        Run "powershell" @("-ExecutionPolicy", "Bypass", "-File", "scripts/setup-kind-registry.ps1")
    }

    Step "Loading image into Kind"
    Run "kind" @("load", "docker-image", "wayfinder-agent:dev", "--name", "wayfinder")

    Step "Deploying Wayfinder"
    Run "kubectl" @("apply", "-f", "deploy/kubernetes/")
    Run "kubectl" @("-n", "wayfinder", "rollout", "status", "daemonset/wayfinder-agent", "--timeout=240s")

    Step "Checking cluster and agent pods"
    kubectl get nodes -o wide
    kubectl get pods -n wayfinder -o wide
    kubectl get daemonset -n wayfinder

    $pods = @(kubectl get pods -n wayfinder -l app=wayfinder -o json | ConvertFrom-Json)
    $items = @($pods.items)
    if ($items.Count -eq 0) {
        Write-Warning "No pods matched label app=wayfinder. Check 'kubectl get pods -n wayfinder -o wide' and the DaemonSet labels."
    } else {
        $notReady = @($items | Where-Object { $_.status.phase -ne "Running" -or $_.status.containerStatuses.Where({ -not $_.ready }).Count -gt 0 })
        if ($notReady.Count -gt 0) {
            kubectl describe pods -n wayfinder
            throw "One or more Wayfinder agent pods are not Ready."
        }
        Write-Host "Wayfinder agent pods are Running and Ready." -ForegroundColor Green
    }

    if ($RunDemo) {
        Step "Configuring containerd for peer image pulls"
        Run "powershell" @("-ExecutionPolicy", "Bypass", "-File", "scripts/configure-wayfinder-containerd.ps1")

        Step "Running peer distribution end-to-end demo"
        & powershell -ExecutionPolicy Bypass -File "scripts/demo-peer-distribution.ps1"
        if ($LASTEXITCODE -ne 0) {
            throw "Peer distribution demo script returned exit code $LASTEXITCODE."
        }

        Step "Running failure and upstream fallback demo"
        & powershell -ExecutionPolicy Bypass -File "scripts/demo-failure-fallback.ps1"
        if ($LASTEXITCODE -ne 0) {
            throw "Failure/fallback demo script returned exit code $LASTEXITCODE."
        }

        Write-Host "`nDemo scripts have finished. Review their PASS/FAIL output and the logs below." -ForegroundColor Yellow
        kubectl get pods -n wayfinder-e2e -o wide
        kubectl logs -n wayfinder -l app=wayfinder --all-containers=true --tail=150
    }

    Step "SUCCESS"
    Write-Host "Build, Go tests, Docker build, Kubernetes deployment, and readiness checks completed." -ForegroundColor Green
    Write-Host "To inspect agents: kubectl logs -n wayfinder -l app=wayfinder --all-containers=true --tail=100"
    Write-Host "To stop and remove the local cluster later: kind delete cluster --name wayfinder"
    if (-not $RunDemo) {
        Write-Host "For the real peer image-distribution and fallback demos, run this script with -RunDemo."
    }
}
catch {
    Write-Host "`nFAILED: $($_.Exception.Message)" -ForegroundColor Red
    Write-Host "`nUseful diagnostics:" -ForegroundColor Yellow
    kubectl get pods -A -o wide 2>$null
    kubectl get events -n wayfinder --sort-by=.lastTimestamp 2>$null | Select-Object -Last 20
    exit 1
}
