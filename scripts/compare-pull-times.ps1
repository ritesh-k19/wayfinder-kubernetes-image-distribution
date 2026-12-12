#!/usr/bin/env pwsh
param(
    [string]$Image = 'prometheus/busybox:latest',
    [string]$UpstreamRegistry = 'quay.io',
    [string]$UpstreamScheme = 'https',
    [string]$RegistryHost = 'wayfinder.local',
    [int]$AgentPort = 8080,
    [string]$Namespace = 'wayfinder',
    [string[]]$SeedNodes = @('wayfinder-worker', 'wayfinder-worker2'),
    [string]$RequesterNode = 'wayfinder-control-plane',
    [int]$Runs = 3,
    [string]$OutputCsv = 'results/peer-vs-upstream.csv'
)

$ErrorActionPreference = 'Continue'
$port = 18102

function Get-AgentPod([string]$Node) {
    $json = kubectl -n $Namespace get pods -l app.kubernetes.io/component=agent -o json 2>$null | Out-String
    if (-not $json.Trim()) { throw "Could not get Wayfinder agent pods." }
    $item = (($json | ConvertFrom-Json).items | Where-Object { $_.spec.nodeName -eq $Node } | Select-Object -First 1)
    if (-not $item) { throw "No Wayfinder agent pod found on node '$Node'." }
    return $item.metadata.name
}

function Invoke-AgentRequest {
    param([string]$Node,[string]$Method='GET',[string]$Path='/v2/',$Body=$null,[int]$TimeoutSec=300)
    $pod = Get-AgentPod $Node
    $errFile = Join-Path $env:TEMP "wf-pf-$port.err"
    $forward = Start-Process -PassThru -NoNewWindow kubectl -ArgumentList @('-n',$Namespace,'port-forward',"pod/$pod","$port`:8080") -RedirectStandardError $errFile
    try {
        $ready = $false
        for ($i=0; $i -lt 40; $i++) {
            Start-Sleep -Milliseconds 500
            try {
                if ((Invoke-WebRequest -Uri "http://127.0.0.1:$port/healthz" -UseBasicParsing -TimeoutSec 2).StatusCode -eq 200) {
                    $ready = $true; break
                }
            } catch {}
        }
        if (-not $ready) { throw "Port-forward to $Node did not become ready." }
        $p = @{Uri="http://127.0.0.1:$port$Path";Method=$Method;TimeoutSec=$TimeoutSec;UseBasicParsing=$true}
        if ($null -ne $Body) { $p.Body=$Body; $p.ContentType='application/json' }
        return Invoke-RestMethod @p
    }
    finally {
        if ($forward) { Stop-Process -Id $forward.Id -Force -ErrorAction SilentlyContinue }
        Start-Sleep -Milliseconds 300
    }
}

function Remove-Image([string]$Node,[string]$Ref) {
    docker exec $Node crictl rmi $Ref 2>&1 | Out-Null
    docker exec $Node ctr images rm $Ref 2>&1 | Out-Null
}

function Timed-Pull([string]$Node,[string]$Ref) {
    Remove-Image $Node $Ref
    $sw = [Diagnostics.Stopwatch]::StartNew()
    $out = docker exec $Node crictl pull $Ref 2>&1 | Out-String
    $sw.Stop()
    [pscustomobject]@{Ok=($LASTEXITCODE -eq 0);Ms=[int]$sw.Elapsed.TotalMilliseconds;Output=$out.Trim()}
}

function Agent-Images([string]$Node) {
    $r = Invoke-AgentRequest $Node -Path '/images'
    if ($null -eq $r.images) { return @() }
    return @($r.images | ForEach-Object {$_.reference})
}

function Clear-RequesterStore([string]$Node) {
    if ((Agent-Images $Node).Count -eq 0) { return }
    $pod = Get-AgentPod $Node
    kubectl -n $Namespace delete pod $pod --force --grace-period=0 2>&1 | Out-Null
    for ($i=0; $i -lt 30; $i++) {
        Start-Sleep -Seconds 2
        try {
            if ((Invoke-AgentRequest $Node -Path '/images').image_count -eq 0) { return }
        } catch {}
    }
    throw "Requester Wayfinder store did not become empty."
}

function Stats([double[]]$v) {
    if ($v.Count -eq 0) { return [pscustomobject]@{Avg=$null;Min=$null;Max=$null;N=0} }
    [pscustomobject]@{
        Avg=[math]::Round(($v|Measure-Object -Average).Average,1)
        Min=($v|Measure-Object -Minimum).Minimum
        Max=($v|Measure-Object -Maximum).Maximum
        N=$v.Count
    }
}

$UpstreamRef = "$UpstreamRegistry/$Image"
$PeerRef = "${RegistryHost}:${AgentPort}/$Image"

Write-Host "`n==========================================================" -ForegroundColor Green
Write-Host " WAYFINDER: UPSTREAM vs PEER PULL PERFORMANCE TEST" -ForegroundColor Green
Write-Host "=========================================================="
Write-Host "Image     : $Image"
Write-Host "Upstream  : $UpstreamRef"
Write-Host "Wayfinder : $PeerRef"
Write-Host "Requester : $RequesterNode"
Write-Host "Peers     : $($SeedNodes -join ', ')"
Write-Host "Runs      : $Runs`n"

if (-not (Test-Path 'go.mod')) { throw "Run this from the Wayfinder repository root." }
foreach ($c in @('docker','kubectl')) {
    if (-not (Get-Command $c -ErrorAction SilentlyContinue)) { throw "$c is not on PATH." }
}
Get-AgentPod $RequesterNode | Out-Null

$mirrorPath="/etc/containerd/certs.d/${RegistryHost}:${AgentPort}/hosts.toml"
$cfg=docker exec $RequesterNode sh -c "test -f '$mirrorPath' && echo present" 2>&1 | Out-String
if ($cfg -notmatch 'present') {
    throw "Containerd on $RequesterNode has no mirror config for ${RegistryHost}:${AgentPort}."
}

Write-Host "Prerequisites passed." -ForegroundColor Green

Write-Host "`n==========================================================" -ForegroundColor Yellow
Write-Host " SEEDING PEERS" -ForegroundColor Yellow
Write-Host "=========================================================="

foreach ($n in $SeedNodes) {
    Write-Host "`nSeeding $n..."
    $body=@{reference=$Image;source=$UpstreamRegistry;scheme=$UpstreamScheme}|ConvertTo-Json -Compress
    $r=Invoke-AgentRequest $n -Method POST -Path '/images' -Body $body
    if ((Agent-Images $n) -notcontains $Image) {
        throw "$n does not advertise $Image after seeding."
    }
    Write-Host "Confirmed: $n holds $Image" -ForegroundColor Green
    if ($r.digest) { Write-Host "Digest: $($r.digest)" -ForegroundColor DarkGray }
}

Write-Host "`n==========================================================" -ForegroundColor Yellow
Write-Host " PHASE A: DIRECT UPSTREAM PULL" -ForegroundColor Yellow
Write-Host "=========================================================="
$upstreamMs=@()

for ($i=1;$i -le $Runs;$i++) {
    Write-Host "`nRun $i/$Runs"
    Remove-Image $RequesterNode $UpstreamRef
    Remove-Image $RequesterNode $Image
    $r=Timed-Pull $RequesterNode $UpstreamRef
    if ($r.Ok) {
        $upstreamMs += $r.Ms
        Write-Host "DIRECT UPSTREAM: $($r.Ms) ms" -ForegroundColor Green
    } else {
        Write-Host "DIRECT UPSTREAM FAILED`n$($r.Output)" -ForegroundColor Red
    }
    Remove-Image $RequesterNode $UpstreamRef
    Remove-Image $RequesterNode $Image
}

Write-Host "`n==========================================================" -ForegroundColor Yellow
Write-Host " PHASE B: WAYFINDER PEER PULL" -ForegroundColor Yellow
Write-Host "=========================================================="
$peerMs=@()

for ($i=1;$i -le $Runs;$i++) {
    Write-Host "`nRun $i/$Runs"
    Remove-Image $RequesterNode $PeerRef
    Remove-Image $RequesterNode $Image
    Clear-RequesterStore $RequesterNode

    $r=Timed-Pull $RequesterNode $PeerRef
    $pod=Get-AgentPod $RequesterNode
    $logs=kubectl -n $Namespace logs $pod --since=60s 2>&1 | Out-String -Stream
    $line=$logs|Select-String 'image served from wayfinder peer|served from peer|image served from'|Select-Object -Last 1

    if ($r.Ok) {
        Write-Host "Wayfinder pull: $($r.Ms) ms" -ForegroundColor Green
        if ($line) { Write-Host "Log: $($line.ToString().Trim())" -ForegroundColor DarkGray }
        if ($line -match 'image served from wayfinder peer|served from peer') {
            $peerMs += $r.Ms
            Write-Host "VALID PEER RUN" -ForegroundColor Green
        } else {
            Write-Host "Pull succeeded, but peer service was not confirmed; run discarded." -ForegroundColor Yellow
        }
    } else {
        Write-Host "WAYFINDER PULL FAILED`n$($r.Output)" -ForegroundColor Red
    }

    Remove-Image $RequesterNode $PeerRef
    Remove-Image $RequesterNode $Image
}

$us=Stats $upstreamMs
$ps=Stats $peerMs

New-Item -ItemType Directory -Force -Path (Split-Path $OutputCsv) | Out-Null
$rows=@()
for ($i=0;$i -lt $upstreamMs.Count;$i++) {$rows += [pscustomobject]@{side='upstream';run=$i+1;elapsed_ms=$upstreamMs[$i]}}
for ($i=0;$i -lt $peerMs.Count;$i++) {$rows += [pscustomobject]@{side='wayfinder-peer';run=$i+1;elapsed_ms=$peerMs[$i]}}
if ($rows.Count -gt 0) {$rows|Export-Csv $OutputCsv -NoTypeInformation}

Write-Host "`n==========================================================" -ForegroundColor Green
Write-Host " FINAL RESULTS" -ForegroundColor Green
Write-Host "=========================================================="
Write-Host "Direct upstream: $($us.Avg) ms average | $($us.N) valid runs"
Write-Host "Wayfinder peer : $($ps.Avg) ms average | $($ps.N) valid peer runs"

if ($us.N -gt 0 -and $ps.N -gt 0) {
    $speed=[math]::Round($us.Avg/$ps.Avg,2)
    $imp=[math]::Round((($us.Avg-$ps.Avg)/$us.Avg)*100,2)
    Write-Host "Average ratio  : ${speed}x"
    Write-Host "Time difference: ${imp}%"
} else {
    Write-Host "No valid comparison could be calculated." -ForegroundColor Yellow
}

Write-Host "`nCSV: $OutputCsv" -ForegroundColor Cyan
Write-Host "==========================================================`n" -ForegroundColor Green
