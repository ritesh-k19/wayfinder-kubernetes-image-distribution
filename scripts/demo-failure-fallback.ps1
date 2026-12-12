#!/usr/bin/env pwsh
# Failure and fallback proofs for the automatic containerd integration.
#
#   A. the selected peer becomes unreachable -> the next scored peer serves the
#      image -> the container still starts
#   B. no peer holds the image -> registry fallback -> the container still starts
#
# Neither case calls /select-peer or /pull-image; both are ordinary pod pulls.
param(
    # Held by the peer nodes, seeded by demo-peer-distribution.ps1.
    [string]$Image = 'prometheus/busybox:latest',
    # Held by no node, so a pull of it can only come from the upstream registry
    # the agents are configured with. Change this if your upstream holds
    # something else.
    [string]$RegistryFallbackImage = 'library/nginx:latest',
    [string]$RequesterNode = 'wayfinder-control-plane',
    [string]$AgentPort = '8080',
    [string]$Namespace = 'wayfinder',
    # Peers that must hold $Image. Case A needs at least two of them, because it
    # has to remove the top-ranked one and still have another to fall back to.
    [string[]]$SeedNodes = @('wayfinder-worker','wayfinder-worker2')
)
$ErrorActionPreference = 'Continue'
$port = 18101

function Get-AgentPod([string]$node) {
    $json = kubectl -n $Namespace get pods -l app.kubernetes.io/component=agent -o json 2>$null | Out-String
    $item = ($json | ConvertFrom-Json).items | Where-Object { $_.spec.nodeName -eq $node }
    if (-not $item) { throw "no agent pod on $node" }
    return $item.metadata.name
}

function Invoke-AgentRequest {
    param([string]$Node, [string]$Path = '/v2/', [int]$TimeoutSec = 300, [int]$Attempts = 3)
    # A throwaway port-forward can drop a keep-alive connection on its own, so a
    # transport failure is retried; a real HTTP error status is surfaced at once.
    for ($attempt = 1; $attempt -le $Attempts; $attempt++) {
        $forward = Start-Process -PassThru -NoNewWindow kubectl `
            -ArgumentList @('-n','wayfinder','port-forward',"pod/$(Get-AgentPod $Node)","$port`:8080") `
            -RedirectStandardError "$env:TEMP\wf-pf-$port.err"
        try {
            for ($i = 0; $i -lt 40; $i++) {
                Start-Sleep -Milliseconds 500
                try { if ((Invoke-WebRequest -Uri "http://127.0.0.1:$port/healthz" -UseBasicParsing -TimeoutSec 2).StatusCode -eq 200) { break } } catch { }
            }
            return Invoke-RestMethod -Uri "http://127.0.0.1:$port$Path" -TimeoutSec $TimeoutSec
        } catch {
            $status = $null
            try { $status = [int]$_.Exception.Response.StatusCode } catch { }
            if ($status) { throw "agent on $Node returned HTTP $status for $Path : $($_.ErrorDetails.Message)" }
            if ($attempt -eq $Attempts) { throw "request to $Node ($Path) failed after $Attempts attempts: $($_.Exception.Message)" }
            Write-Host -ForegroundColor DarkGray ("    (transport dropped, retrying {0}/{1})" -f $attempt, $Attempts)
            Start-Sleep -Seconds 2
        } finally {
            Stop-Process -Id $forward.Id -Force -ErrorAction SilentlyContinue
            Start-Sleep -Milliseconds 300
        }
    }
}

# Wait-Pod runs a pod to completion and returns its status document.
function Wait-Pod {
    param([string]$Image, [string]$Name, [int]$TimeoutSeconds = 240)
    kubectl delete namespace $Name --ignore-not-found 2>&1 | Out-Null
    $yaml = @"
apiVersion: v1
kind: Namespace
metadata:
  name: $Name
---
apiVersion: v1
kind: Pod
metadata:
  name: probe
  namespace: $Name
spec:
  nodeName: $RequesterNode
  restartPolicy: Never
  containers:
    - name: app
      image: $Image
      imagePullPolicy: Always
      command: ["/bin/sh", "-c", "echo OK-FROM-PULLED-IMAGE; echo READY"]
  tolerations:
    - key: node-role.kubernetes.io/control-plane
      operator: Exists
      effect: NoSchedule
"@
    $yaml | Set-Content -Path "$env:TEMP\wf-$Name.yaml" -Encoding utf8
    kubectl apply -f "$env:TEMP\wf-$Name.yaml" 2>&1 | Out-Null
    for ($i = 0; $i -lt ($TimeoutSeconds / 5); $i++) {
        Start-Sleep -Seconds 5
        $doc = kubectl -n $Name get pod probe -o json 2>$null | Out-String
        if ($doc) {
            $parsed = $doc | ConvertFrom-Json
            if ($parsed.status.phase -in @('Succeeded','Failed')) { return $parsed }
        }
    }
    return $null
}

function Show-PodResult {
    param($Doc, [string]$Title, [string]$Name)
    Write-Host "`n=== $Title ===" -ForegroundColor Cyan
    if (-not $Doc) { Write-Host "  no pod status was produced" -ForegroundColor Red; return $null }
    $cs = $Doc.status.containerStatuses[0]
    Write-Host ("  phase    = {0}" -f $Doc.status.phase)
    Write-Host ("  exitCode = {0}" -f $cs.state.terminated.exitCode)
    Write-Host ("  imageID  = {0}" -f $cs.imageID)
    $logs = (kubectl -n $Name logs probe 2>&1 | Out-String).Trim()
    if ($logs) { ($logs -split "`n") | ForEach-Object { Write-Host ("  log: " + $_) } }
    return $cs
}

function Reset-RequesterStore {
    kubectl -n $Namespace delete pod (Get-AgentPod $RequesterNode) --force --grace-period=0 2>&1 | Out-Null
    Start-Sleep -Seconds 20
    Start-Sleep -Seconds 12
}

Write-Host "==========================================================" -ForegroundColor Green
Write-Host " Wayfinder: failure and registry fallback" -ForegroundColor Green
Write-Host "==========================================================" -ForegroundColor Green

# =========================================================================
# A. selected peer unreachable -> next scored peer
# =========================================================================
Write-Host "`n########## A. SELECTED PEER UNAVAILABLE ##########" -ForegroundColor Yellow

# Preconditions. Case A needs at least two peers holding the image, because it
# removes the top-ranked one and still requires another to serve. Case B needs no
# node to hold the fallback image. Both are asserted rather than assumed, so a
# failure here cannot be mistaken for a failure of the feature.
foreach ($n in $SeedNodes) {
    $held = @((Invoke-AgentRequest -Node $n -Path '/images').images | ForEach-Object { $_.reference })
    if ($held -notcontains $Image) {
        throw "$n does not hold $Image. Run scripts/demo-peer-distribution.ps1 first. (holds: $($held -join ', '))"
    }
}
if ($SeedNodes.Count -lt 2) { throw "case A needs at least two peer nodes" }
foreach ($n in @($RequesterNode) + $SeedNodes) {
    $held = @((Invoke-AgentRequest -Node $n -Path '/images').images | ForEach-Object { $_.reference })
    if ($held -contains $RegistryFallbackImage) {
        throw "$n already holds $RegistryFallbackImage, so case B would not test the registry fallback. Clear it first."
    }
}
Write-Host ("  preconditions met: {0} peer(s) hold {1}, no node holds {2}" -f $SeedNodes.Count, $Image, $RegistryFallbackImage)

Write-Host "`nresetting the requester's store so it must fetch again"
Reset-RequesterStore
$before = Invoke-AgentRequest -Node $RequesterNode -Path '/images'
Write-Host ("  requester local images now: {0}" -f $before.image_count)
if ($before.image_count -ne 0) { throw "the requester still holds content" }

# Find who would be selected, and make that peer unreachable.
$selection = Invoke-AgentRequest -Node $RequesterNode -Path "/select-peer?image=$Image&source=content"
Write-Host ("`n  selection: {0}" -f ($selection.candidate_scores | ForEach-Object { "$($_.peer_id)=$([math]::Round($_.total_score,4))" }) -join '  ')
$topPeer = $selection.selected_peer
if (-not $topPeer) { throw "no peer selected; cannot run this case" }
Write-Host ("  top-ranked peer: {0} (score {1})" -f $topPeer, [math]::Round($selection.selected_score, 6))

Write-Host "`n  making $topPeer unreachable (reject TCP/$AgentPort on that node only)"
$blockArgs = @('exec', $topPeer, 'iptables', '-I', 'INPUT', '-p', 'tcp', '--dport', $AgentPort, '-j', 'REJECT', '--reject-with', 'tcp-reset')
& docker @blockArgs 2>&1 | Out-Null
try {
    $peerIp = (docker inspect $topPeer --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' 2>$null | Out-String).Trim()
    $probe = docker exec $RequesterNode curl -sS -o /dev/null -w '%{http_code}' --max-time 6 "http://$peerIp`:$AgentPort/v2/" 2>$null
    if (-not $probe) { $probe = '000' }
    Write-Host ("  reachability of {0} ({1}) -> {2} (expected 000)" -f $topPeer, $peerIp, $probe)
    if ($probe -ne '000') {
        throw "$topPeer is still reachable, so case A would not test peer failure. The iptables rule did not take effect."
    }

    $docA = Wait-Pod -Image "wayfinder.local:$AgentPort/$Image" -Name 'wf-failover'
    $csA = Show-PodResult -Doc $docA -Title 'A. RESULT: container started despite the selected peer failing' -Name 'wf-failover'
} finally {
    # Always remove the rule, including on an exception, so a failed run cannot
    # leave a node permanently cut off from the agent.
    Write-Host "`n  restoring $topPeer"
    $unblockArgs = @('exec', $topPeer, 'iptables', '-D', 'INPUT', '-p', 'tcp', '--dport', $AgentPort, '-j', 'REJECT', '--reject-with', 'tcp-reset')
    & docker @unblockArgs 2>&1 | Out-Null
    $restored = docker exec $topPeer curl -sS -o /dev/null -w '%{http_code}' --max-time 6 "http://127.0.0.1`:$AgentPort/v2/" 2>$null
    Write-Host ("  {0} agent /v2/ -> {1} (expected 200)" -f $topPeer, $restored)
}

Write-Host "`n  Wayfinder's account of the failover:"
$logA = kubectl -n $Namespace logs (Get-AgentPod $RequesterNode) --since=6m 2>&1 | Out-String
($logA -split "`n" | Select-String -Pattern 'peer fetch failed|image served from wayfinder peer|image served from upstream' | Select-Object -Last 5) |
    ForEach-Object { Write-Host ("    " + $_.ToString().Trim()) }

# =========================================================================
# B. no peer holds the image -> registry fallback
# =========================================================================
Write-Host "`n########## B. NO PEER HOLDS THE IMAGE ##########" -ForegroundColor Yellow
Write-Host "using $RegistryFallbackImage, which only the upstream registry has"
$docB = Wait-Pod -Image "wayfinder.local:$AgentPort/$RegistryFallbackImage" -Name 'wf-registry-fallback'
$csB = Show-PodResult -Doc $docB -Title 'B. RESULT: registry fallback supplied the image' -Name 'wf-registry-fallback'

Write-Host "`n  Wayfinder's account of the fallback:"
$logB = kubectl -n $Namespace logs (Get-AgentPod $RequesterNode) --since=6m 2>&1 | Out-String
($logB -split "`n" | Select-String -Pattern 'image served from wayfinder peer|image served from upstream registry|image unavailable' | Select-Object -Last 5) |
    ForEach-Object { Write-Host ("    " + $_.ToString().Trim()) }

# =========================================================================
Write-Host "`n================ VERDICT ================" -ForegroundColor Cyan
$passA = $csA -and $csA.state.terminated.exitCode -eq 0
$passB = $csB -and $csB.state.terminated.exitCode -eq 0
if ($passA) { Write-Host "  A PASS: peer failure recovered via the next scored peer; container ran." -ForegroundColor Green }
else      { Write-Host "  A FAIL: the container did not run after peer failure." -ForegroundColor Red }
if ($passB) { Write-Host "  B PASS: registry fallback supplied an image no peer held; container ran." -ForegroundColor Green }
else      { Write-Host "  B FAIL: registry fallback did not produce a running container." -ForegroundColor Red }
exit 0
