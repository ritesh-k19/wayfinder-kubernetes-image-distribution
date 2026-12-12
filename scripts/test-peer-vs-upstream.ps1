#!/usr/bin/env pwsh
# Real timing comparison: pulling an image straight from its upstream registry
# vs. pulling the SAME image through the Wayfinder mirror from a peer.
#
# Both sides use `crictl pull`, which calls containerd's CRI PullImage RPC --
# the exact same path kubelet itself uses -- so this is a real pull, not a
# simulation, and not a raw loopback byte copy. The only thing that differs
# between the two phases is which registry host the reference names:
#   upstream: $UpstreamRegistry/$Image            (goes straight to the internet)
#   peer:     $RegistryHost:$AgentPort/$Image      (goes through this node's
#             Wayfinder agent, which runs peer selection on a cache miss)
#
# Prerequisites (not done by this script):
#   1. The Kind cluster is up with the Wayfinder agent DaemonSet rolled out.
#   2. scripts/configure-wayfinder-containerd.ps1 has been run, so every
#      node's containerd has the wayfinder.local:8080 mirror configured.
# If you haven't done both, run those first -- see docs/containerd-integration.md.
param(
    [string]$Image = 'prometheus/busybox:latest',
    [string]$UpstreamRegistry = 'quay.io',
    [string]$UpstreamScheme = 'https',
    [string]$RegistryHost = 'wayfinder.local',
    [int]$AgentPort = 8080,
    [string]$Namespace = 'wayfinder',
    # Nodes seeded with the image, i.e. the peers the requester can pull from.
    [string[]]$SeedNodes = @('wayfinder-worker', 'wayfinder-worker2'),
    # The node whose pulls are timed. It is reset to empty before every peer run.
    [string]$RequesterNode = 'wayfinder-control-plane',
    [int]$Runs = 3,
    [string]$OutputCsv = 'results/peer-vs-upstream.csv'
)
$ErrorActionPreference = 'Continue'
$port = 18102

function Get-AgentPod([string]$node) {
    $json = kubectl -n $Namespace get pods -l app.kubernetes.io/component=agent -o json 2>$null | Out-String
    $item = ($json | ConvertFrom-Json).items | Where-Object { $_.spec.nodeName -eq $node }
    if (-not $item) { throw "no agent pod on $node" }
    return $item.metadata.name
}

function Invoke-AgentRequest {
    param([string]$Node, [string]$Method = 'GET', [string]$Path = '/v2/', $Body = $null, [int]$TimeoutSec = 300, [int]$Attempts = 3)
    for ($attempt = 1; $attempt -le $Attempts; $attempt++) {
        $forward = Start-Process -PassThru -NoNewWindow kubectl `
            -ArgumentList @('-n', $Namespace, 'port-forward', "pod/$(Get-AgentPod $Node)", "$port`:8080") `
            -RedirectStandardError "$env:TEMP\wf-pf-$port.err"
        try {
            $ready = $false
            for ($i = 0; $i -lt 40; $i++) {
                Start-Sleep -Milliseconds 500
                try { if ((Invoke-WebRequest -Uri "http://127.0.0.1:$port/healthz" -UseBasicParsing -TimeoutSec 2).StatusCode -eq 200) { $ready = $true; break } } catch { }
            }
            if (-not $ready) { throw "port-forward to $Node did not become ready" }
            $p = @{ Uri = "http://127.0.0.1:$port$Path"; Method = $Method; TimeoutSec = $TimeoutSec; UseBasicParsing = $true }
            if ($null -ne $Body) { $p.Body = $Body; $p.ContentType = 'application/json' }
            return Invoke-RestMethod @p
        } catch {
            $status = $null
            try { $status = [int]$_.Exception.Response.StatusCode } catch { }
            if ($status) { throw "agent on $Node returned HTTP $status for $Method $Path : $($_.ErrorDetails.Message)" }
            if ($attempt -eq $Attempts) { throw "request to $Node ($Method $Path) failed after $Attempts attempts: $($_.Exception.Message)" }
            Start-Sleep -Seconds 2
        } finally {
            Stop-Process -Id $forward.Id -Force -ErrorAction SilentlyContinue
            Start-Sleep -Milliseconds 300
        }
    }
}

function Invoke-TimedPull([string]$Node, [string]$Ref) {
    # Evict any cached copy first, so this is a cold pull every time.
    docker exec $Node crictl rmi $Ref 2>&1 | Out-Null
    $sw = [System.Diagnostics.Stopwatch]::StartNew()
    $out = docker exec $Node crictl pull $Ref 2>&1 | Out-String
    $sw.Stop()
    return [pscustomobject]@{
        Ok        = ($LASTEXITCODE -eq 0)
        Ms        = [int]$sw.Elapsed.TotalMilliseconds
        Output    = $out.Trim()
    }
}

$UpstreamRef = "$UpstreamRegistry/$Image"
$PeerRef = "${RegistryHost}:${AgentPort}/$Image"

Write-Host "==========================================================" -ForegroundColor Green
Write-Host " Wayfinder: upstream pull vs. peer pull, timed" -ForegroundColor Green
Write-Host "==========================================================" -ForegroundColor Green
Write-Host "  image         : $Image"
Write-Host "  upstream ref  : $UpstreamRef"
Write-Host "  peer ref      : $PeerRef"
Write-Host "  requester node: $RequesterNode"
Write-Host "  peers         : $($SeedNodes -join ', ')"
Write-Host "  runs per side : $Runs"

# --- 0. preconditions -------------------------------------------------------
if (-not (Test-Path 'go.mod')) { throw "Run this from the wayfinder repo root (go.mod not found in the current directory)." }
foreach ($cmd in @('docker', 'kubectl')) {
    if (-not (Get-Command $cmd -ErrorAction SilentlyContinue)) { throw "$cmd is not on PATH" }
}
$mirrorCfg = docker exec $RequesterNode sh -c "test -f '/etc/containerd/certs.d/${RegistryHost}:${AgentPort}/hosts.toml' && echo present" 2>&1 | Out-String
if ($mirrorCfg -notmatch 'present') {
    throw "containerd on $RequesterNode has no mirror config for ${RegistryHost}:${AgentPort}. Run scripts/configure-wayfinder-containerd.ps1 first."
}

# --- 1. seed the peers (not timed: this is setup, not the measurement) -----
foreach ($n in $SeedNodes) {
    Write-Host "`n==> seeding $n from $UpstreamRegistry" -ForegroundColor Cyan
    $body = @{ reference = $Image; source = $UpstreamRegistry; scheme = $UpstreamScheme } | ConvertTo-Json -Compress
    $r = Invoke-AgentRequest -Node $n -Method POST -Path '/images' -Body $body
    $after = Invoke-AgentRequest -Node $n -Path '/images'
    $held = @($after.images | ForEach-Object { $_.reference })
    if ($held -notcontains $Image) { throw "$n does not hold $Image after seeding; the test would be meaningless" }
    Write-Host ("    confirmed: {0} holds {1} (digest={2})" -f $n, $Image, $r.digest) -ForegroundColor DarkGray
}

# --- 2. phase A: direct upstream pulls --------------------------------------
Write-Host "`n=== PHASE A: direct pull from $UpstreamRegistry (bypasses Wayfinder) ===" -ForegroundColor Cyan
$upstreamMs = @()
for ($i = 1; $i -le $Runs; $i++) {
    $res = Invoke-TimedPull -Node $RequesterNode -Ref $UpstreamRef
    if ($res.Ok) {
        $upstreamMs += $res.Ms
        Write-Host ("  run {0}: {1} ms" -f $i, $res.Ms)
    } else {
        Write-Host ("  run {0}: FAILED -> {1}" -f $i, $res.Output) -ForegroundColor Red
    }
}

# --- 3. phase B: peer pulls through the Wayfinder mirror -------------------
Write-Host "`n=== PHASE B: pull via ${RegistryHost}:${AgentPort} (Wayfinder picks a peer) ===" -ForegroundColor Cyan
$peerMs = @()
for ($i = 1; $i -le $Runs; $i++) {
    # Reset the requester's Wayfinder content store so this is a genuine cache
    # miss, not a replay of a store that already has the content.
    $stale = @((Invoke-AgentRequest -Node $RequesterNode -Path '/images').images | ForEach-Object { $_.reference })
    if ($stale.Count -gt 0) {
        kubectl -n $Namespace delete pod (Get-AgentPod $RequesterNode) --force --grace-period=0 2>&1 | Out-Null
        for ($w = 0; $w -lt 30; $w++) {
            Start-Sleep -Seconds 5
            $fresh = Invoke-AgentRequest -Node $RequesterNode -Path '/images'
            if ($fresh.image_count -eq 0) { break }
        }
    }

    $res = Invoke-TimedPull -Node $RequesterNode -Ref $PeerRef
    $reqPod = Get-AgentPod $RequesterNode
    $logLine = (kubectl -n $Namespace logs $reqPod --since=30s 2>&1 | Out-String -Stream |
        Select-String 'image served from' | Select-Object -Last 1)
    $servedFromPeer = $logLine -match 'image served from wayfinder peer'

    if ($res.Ok -and $servedFromPeer) {
        $peerMs += $res.Ms
        Write-Host ("  run {0}: {1} ms  ({2})" -f $i, $res.Ms, $logLine.ToString().Trim())
    } elseif ($res.Ok) {
        Write-Host ("  run {0}: pulled in {1} ms but did NOT come from a peer ({2}) -- discarded" -f `
            $i, $res.Ms, $(if ($logLine) { $logLine.ToString().Trim() } else { 'no log line found' })) -ForegroundColor Yellow
    } else {
        Write-Host ("  run {0}: FAILED -> {1}" -f $i, $res.Output) -ForegroundColor Red
    }
}

# --- 4. summary --------------------------------------------------------------
function Stats([double[]]$values) {
    if ($values.Count -eq 0) { return [pscustomobject]@{ Avg = $null; Min = $null; Max = $null; N = 0 } }
    return [pscustomobject]@{
        Avg = [math]::Round(($values | Measure-Object -Average).Average, 1)
        Min = ($values | Measure-Object -Minimum).Minimum
        Max = ($values | Measure-Object -Maximum).Maximum
        N   = $values.Count
    }
}
$upstreamStats = Stats $upstreamMs
$peerStats = Stats $peerMs

New-Item -ItemType Directory -Force -Path (Split-Path $OutputCsv) | Out-Null
$rows = @()
for ($i = 0; $i -lt $upstreamMs.Count; $i++) { $rows += [pscustomobject]@{ side = 'upstream'; run = $i + 1; elapsed_ms = $upstreamMs[$i] } }
for ($i = 0; $i -lt $peerMs.Count; $i++) { $rows += [pscustomobject]@{ side = 'peer'; run = $i + 1; elapsed_ms = $peerMs[$i] } }
$rows | Export-Csv -Path $OutputCsv -NoTypeInformation

Write-Host "`n===================== Summary =====================" -ForegroundColor Green
Write-Host ("Upstream ({0}): avg={1} ms  min={2} ms  max={3} ms  (n={4})" -f $UpstreamRegistry, $upstreamStats.Avg, $upstreamStats.Min, $upstreamStats.Max, $upstreamStats.N)
Write-Host ("Peer (Wayfinder): avg={0} ms  min={1} ms  max={2} ms  (n={3})" -f $peerStats.Avg, $peerStats.Min, $peerStats.Max, $peerStats.N)
if ($upstreamStats.Avg -and $peerStats.Avg) {
    $speedup = [math]::Round($upstreamStats.Avg / $peerStats.Avg, 2)
    Write-Host ("Peer pull was ~{0}x the speed of the direct upstream pull, on this run." -f $speedup)
}
Write-Host "Raw per-run data: $OutputCsv"
Write-Host ""
Write-Host "Both sides used 'crictl pull', the same CRI call kubelet itself makes, on" -ForegroundColor DarkGray
Write-Host "real content with real digest verification -- this is not a simulation and" -ForegroundColor DarkGray
Write-Host "not a raw loopback copy. What it does NOT control for: the peer and the" -ForegroundColor DarkGray
Write-Host "requester are still containers on the same Docker/Kind network, not nodes in" -ForegroundColor DarkGray
Write-Host "a real datacenter, and the upstream number reflects internet conditions to" -ForegroundColor DarkGray
Write-Host "$UpstreamRegistry at the moment you ran this, which will vary run to run." -ForegroundColor DarkGray

exit 0
