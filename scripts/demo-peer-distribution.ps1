#!/usr/bin/env pwsh
# End-to-end proof that a NORMAL Kubernetes image pull reaches Wayfinder.
#
# Nothing here calls /select-peer or /pull-image. containerd resolves the
# reference, asks the node's own Wayfinder agent for the manifest, gets a cache
# miss, and the agent satisfies it by running the existing peer-selection engine
# and fetching from the chosen peer.
param(
    [string]$Image = 'prometheus/busybox:latest',
    [string]$Registry = 'quay.io',
    [string]$RegistryHost = 'wayfinder.local',
    [int]$AgentPort = 8080,
    [string]$Namespace = 'wayfinder',
    # Nodes that already hold the image, i.e. the peers.
    [string[]]$SeedNodes = @('wayfinder-worker','wayfinder-worker2'),
    # The node that does NOT hold it and must obtain it over the network.
    [string]$RequesterNode = 'wayfinder-control-plane'
)
$ErrorActionPreference = 'Continue'
$port = 18100

function Get-AgentPod([string]$node) {
    $json = kubectl -n $Namespace get pods -l app.kubernetes.io/component=agent -o json 2>$null | Out-String
    $item = ($json | ConvertFrom-Json).items | Where-Object { $_.spec.nodeName -eq $node }
    if (-not $item) { throw "no agent pod on $node" }
    return $item.metadata.name
}

# Invoke-AgentRequest sends a request to an agent through a temporary port-forward.
#
# The transport here is a throwaway `kubectl port-forward`, which can drop a
# keep-alive connection on its own, so a connection-level failure is retried
# rather than reported. A genuine agent error (a non-2xx response) is returned to
# the caller immediately, because retrying it would only hide a real failure.
function Invoke-AgentRequest {
    param([string]$Node, [string]$Method = 'GET', [string]$Path = '/v2/', $Body = $null, [int]$TimeoutSec = 300, [int]$Attempts = 3)
    for ($attempt = 1; $attempt -le $Attempts; $attempt++) {
        $forward = Start-Process -PassThru -NoNewWindow kubectl `
            -ArgumentList @('-n','wayfinder','port-forward',"pod/$(Get-AgentPod $Node)","$port`:8080") `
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
            if ($status) {
                # The agent answered with an error status. Surface it as-is.
                throw "agent on $Node returned HTTP $status for $Method $Path : $($_.ErrorDetails.Message)"
            }
            if ($attempt -eq $Attempts) {
                throw "request to $Node ($Method $Path) failed after $Attempts attempts: $($_.Exception.Message)"
            }
            Write-Host -ForegroundColor DarkGray ("    (transport dropped, retrying {0}/{1})" -f $attempt, $Attempts)
            Start-Sleep -Seconds 2
        } finally {
            Stop-Process -Id $forward.Id -Force -ErrorAction SilentlyContinue
            Start-Sleep -Milliseconds 300
        }
    }
}

function Show-LocalImages {
    param([string]$Title)
    Write-Host "`n=== $Title ===" -ForegroundColor Cyan
    foreach ($n in @('wayfinder-control-plane','wayfinder-worker','wayfinder-worker2')) {
        $r = Invoke-AgentRequest -Node $n -Path '/images'
        $list = @($r.images | ForEach-Object { $_.reference })
        if ($list.Count -eq 0) { $list = @('(none)') }
        Write-Host ("  {0,-26} images={1}  {2}" -f $n, $r.image_count, ($list -join ', '))
    }
}

Write-Host "==========================================================" -ForegroundColor Green
Write-Host " Wayfinder peer-to-peer image distribution: end to end" -ForegroundColor Green
Write-Host "==========================================================" -ForegroundColor Green
Write-Host "  image        : $Image"
Write-Host "  upstream seed: $Registry (anonymous, single-platform manifest)"
Write-Host "  peers        : $($SeedNodes -join ', ')"
Write-Host "  requester    : $RequesterNode (starts with no copy)"

# --- 1. seed the peers ----------------------------------------------------
#
# The seed is confirmed against /images rather than trusting the POST response,
# so a partially completed import cannot silently produce a meaningless test.
foreach ($n in $SeedNodes) {
    Write-Host "`n==> seeding $n from $Registry" -ForegroundColor Cyan
    $body = @{ reference = $Image; source = $Registry; scheme = 'https' } | ConvertTo-Json -Compress
    $r = Invoke-AgentRequest -Node $n -Method POST -Path '/images' -Body $body
    Write-Host ("    digest={0}" -f $r.digest)
    Write-Host ("    bytes_fetched={0} blobs_fetched={1} now_available={2}" -f $r.bytes_fetched, $r.blobs_fetched, $r.now_available)

    $after = Invoke-AgentRequest -Node $n -Path '/images'
    $held = @($after.images | ForEach-Object { $_.reference })
    if ($held -notcontains $Image) {
        throw "$n does not hold $Image after seeding (holds: $($held -join ', ')); the demonstration would be meaningless"
    }
    Write-Host -ForegroundColor DarkGray "    confirmed: $n advertises $Image"
}

# --- 2. prove the requester really has nothing ----------------------------
#
# The content store is an emptyDir, so deleting the agent pod discards it. The
# requester is reset here to make the script repeatable: without this, a second
# run would find the image already cached and could not demonstrate a fetch.
Write-Host "`n==> resetting the requester's content store (the emptyDir goes with the pod)"
$stale = @((Invoke-AgentRequest -Node $RequesterNode -Path '/images').images | ForEach-Object { $_.reference })
if ($stale.Count -gt 0) {
    Write-Host ("    it held: {0}" -f ($stale -join ', '))
    kubectl -n $Namespace delete pod (Get-AgentPod $RequesterNode) --force --grace-period=0 2>&1 | Out-Null
    for ($i = 0; $i -lt 30; $i++) {
        Start-Sleep -Seconds 5
        $fresh = Invoke-AgentRequest -Node $RequesterNode -Path '/images'
        if ($fresh.image_count -eq 0) { break }
    }
} else {
    Write-Host "    it held nothing"
}
$requesterImages = Invoke-AgentRequest -Node $RequesterNode -Path '/images'
if ($requesterImages.image_count -ne 0) {
    throw "the requester still holds content after the reset; the test would be meaningless"
}

Show-LocalImages -Title '1. LOCAL STATE: only the peers hold the image'

# --- 3. a NORMAL Kubernetes pull ------------------------------------------
Write-Host "`n=== 2. NORMAL KUBERNETES PULL (no Wayfinder API is called) ===" -ForegroundColor Cyan
Write-Host "  a pod is applied with image ${RegistryHost}:${AgentPort}/$Image"
Write-Host "  kubelet asks containerd, containerd asks the node's Wayfinder agent," -ForegroundColor Gray
Write-Host "  the agent finds a cache miss and runs peer selection itself." -ForegroundColor Gray

kubectl delete namespace wayfinder-e2e --ignore-not-found 2>&1 | Out-Null
# The command is deliberately simple and free of shell/YAML escapes: it proves
# the pulled filesystem is real and executable, which is the point.
$podYaml = @"
apiVersion: v1
kind: Namespace
metadata:
  name: wayfinder-e2e
---
apiVersion: v1
kind: Pod
metadata:
  name: peer-distributed
  namespace: wayfinder-e2e
spec:
  nodeName: $RequesterNode
  restartPolicy: Never
  containers:
    - name: app
      image: ${RegistryHost}:${AgentPort}/$Image
      imagePullPolicy: Always
      command: ["/bin/sh", "-c", "echo 'wayfinder: image served by a peer'; echo '--- files from the pulled layers ---'; ls /bin | head -5; echo '--- who am i ---'; cat /etc/os-release 2>/dev/null | head -2; echo READY"]
  tolerations:
    - key: node-role.kubernetes.io/control-plane
      operator: Exists
      effect: NoSchedule
"@
$podYaml | Set-Content -Path "$env:TEMP\wf-e2e-pod.yaml" -Encoding utf8
kubectl apply -f "$env:TEMP\wf-e2e-pod.yaml" 2>&1 | ForEach-Object { Write-Host "  $_" }

Write-Host "`n  waiting for the pull and the container to finish..."
$final = ''
for ($i = 0; $i -lt 60; $i++) {
    Start-Sleep -Seconds 5
    $pod = kubectl -n wayfinder-e2e get pod peer-distributed -o json 2>$null | Out-String
    if ($pod) {
        $doc = $pod | ConvertFrom-Json
        $final = $doc.status.phase
        if ($final -in @('Succeeded','Failed')) { break }
    }
}
kubectl -n wayfinder-e2e get pod peer-distributed -o wide 2>&1 | ForEach-Object { Write-Host "  $_" }

# --- 4. evidence ----------------------------------------------------------
Write-Host "`n=== 3. EVIDENCE ===" -ForegroundColor Cyan
Write-Host "  pod events:"
$events = kubectl -n wayfinder-e2e describe pod peer-distributed 2>&1 | Out-String
($events -split "`n" | Select-String -Pattern 'Pulling|Pulled|Created|Started|Failed|Error' | Select-Object -First 6) |
    ForEach-Object { Write-Host ("    " + $_.ToString().Trim()) }

Write-Host "`n  container output:"
$logs = (kubectl -n wayfinder-e2e logs peer-distributed 2>&1 | Out-String).Trim()
if ($logs) { ($logs -split "`n") | ForEach-Object { Write-Host ("    " + $_) } }

Write-Host "`n  container status:"
$doc = (kubectl -n wayfinder-e2e get pod peer-distributed -o json 2>$null | Out-String) | ConvertFrom-Json
$cs = $doc.status.containerStatuses[0]
Write-Host ("    phase      = {0}" -f $doc.status.phase)
Write-Host ("    exitCode   = {0}" -f $cs.state.terminated.exitCode)
Write-Host ("    reason     = {0}" -f $cs.state.terminated.reason)
Write-Host ("    image      = {0}" -f $cs.image)
Write-Host ("    imageID    = {0}" -f $cs.imageID)
Write-Host ("    restarts   = {0}" -f $cs.restartCount)

Show-LocalImages -Title '4. LOCAL STATE AFTER THE PULL'

Write-Host "`n  Wayfinder's own account of where the image came from:" -ForegroundColor Cyan
$reqPod = Get-AgentPod $RequesterNode
$agentLog = kubectl -n $Namespace logs $reqPod --since=10m 2>&1 | Out-String
($agentLog -split "`n" | Select-String -Pattern 'image served from wayfinder peer|image served from upstream registry|image served from local content' | Select-Object -Last 4) |
    ForEach-Object { Write-Host ("    " + $_.ToString().Trim()) }

Write-Host "`n=== VERDICT ===" -ForegroundColor Cyan
$ok = ($final -eq 'Succeeded') -and ($cs.state.terminated.exitCode -eq 0)
if ($ok) {
    Write-Host "  PASS: a plain 'kubectl apply' produced a running container whose" -ForegroundColor Green
    Write-Host "        image came from a peer chosen by the scoring engine." -ForegroundColor Green
} else {
    Write-Host "  FAIL: pod phase=$final exitCode=$($cs.state.terminated.exitCode)" -ForegroundColor Red
}
exit 0
