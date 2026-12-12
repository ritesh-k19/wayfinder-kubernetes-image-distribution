# Deploy the Wayfinder agent DaemonSet with a per-node Wayfinder content store,
# then prove which nodes actually hold an image.
#
# The registry runs as a container on the Kind Docker network, which is outside
# the pod network, so the agents are pointed at it by IP. Pods can reach the
# Docker bridge because every Kind node is itself attached to that network.
#
# The agent image is distroless and has no HTTP client, so this script reaches
# each agent with "kubectl port-forward" from the host rather than "kubectl exec".
#
# Usage:  scripts/setup-kind-images.ps1
param(
    [string]$Reference = 'wayfinder/fixture:v1',
    [string]$ContainerName = 'wayfinder-registry',
    [string]$Namespace = 'wayfinder',
    [string]$Image = 'wayfinder-agent:dev',
    # Nodes deliberately left without the image, so the demonstration includes a
    # peer that genuinely does not have the content.
    [string[]]$SkipImportOn = @('wayfinder-control-plane'),
    # Skip the DaemonSet rollout when the agent is already deployed.
    [switch]$SkipDeploy
)

# Errors are not promoted to terminating: kubectl and docker both write progress
# to stderr, and several calls fail harmlessly. Every step that matters checks
# explicitly.
$ErrorActionPreference = 'Continue'

$repoRoot = Split-Path -Parent $PSScriptRoot
$dsPath   = Join-Path $repoRoot 'deploy/kubernetes/daemonset.yaml'
$port     = 18080

function Get-KindNodes {
    $names = docker ps --filter 'label=io.x-k8s.kind.cluster' --format '{{.Names}}' 2>$null
    return @($names | ForEach-Object { $_.ToString().Trim() } | Where-Object { $_ })
}

# Get-AgentPods returns node name -> pod name, and pod name -> node name.
function Get-AgentPods {
    $map = @{}
    $json = kubectl -n $Namespace get pods -l app.kubernetes.io/component=agent -o json 2>$null | Out-String
    if (-not $json) { return $map }
    $doc = $json | ConvertFrom-Json
    foreach ($item in $doc.items) {
        $map[$item.spec.nodeName] = $item.metadata.name
    }
    return $map
}

# Invoke-Agent sends a request to an agent through a temporary port-forward and
# returns the decoded JSON, or throws with the status and body.
function Invoke-Agent {
    param(
        [string]$Pod,
        [string]$Method = 'GET',
        [string]$Path = '/images',
        $Body = $null,
        [int]$TimeoutSec = 60
    )
    $forward = Start-Process -PassThru -NoNewWindow kubectl `
        -ArgumentList @('-n', $Namespace, 'port-forward', $Pod, "$port`:8080") `
        -RedirectStandardError "$env:TEMP\wayfinder-pf-$port.err"
    try {
        # Wait for the forward to accept connections.
        $ready = $false
        for ($i = 0; $i -lt 30; $i++) {
            Start-Sleep -Milliseconds 500
            try {
                $probe = Invoke-WebRequest -Uri "http://127.0.0.1:$port/healthz" -UseBasicParsing -TimeoutSec 2
                if ($probe.StatusCode -eq 200) { $ready = $true; break }
            } catch { }
        }
        if (-not $ready) { throw "port-forward to $Pod did not become ready" }

        $params = @{
            Uri             = "http://127.0.0.1:$port$Path"
            Method          = $Method
            UseBasicParsing = $true
            TimeoutSec      = $TimeoutSec
        }
        if ($null -ne $Body) {
            $params.Body = $Body
            $params.ContentType = 'application/json'
        }
        $response = Invoke-WebRequest @params
        $text = if ($response.Content -is [byte[]]) {
            [System.Text.Encoding]::UTF8.GetString($response.Content)
        } else {
            [string]$response.Content
        }
        return [pscustomobject]@{
            Status = $response.StatusCode
            Text   = $text
            Json   = ($text | ConvertFrom-Json)
        }
    } finally {
        Stop-Process -Id $forward.Id -Force -ErrorAction SilentlyContinue
        Start-Sleep -Milliseconds 300
    }
}

# --- 1. resolve the registry address ----------------------------------------
$registryIP = (docker inspect $ContainerName --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' 2>$null | Out-String).Trim()
if (-not $registryIP) {
    throw "registry container $ContainerName not found; run scripts/setup-kind-registry.ps1 first"
}
$registryAddress = "${registryIP}:5000"
Write-Host "==> registry address: $registryAddress" -ForegroundColor Cyan

# --- 2. confirm every node can reach it -------------------------------------
Write-Host "`n==> node reachability of the registry" -ForegroundColor Cyan
foreach ($node in (Get-KindNodes)) {
    $code = docker exec $node curl -sS -o /dev/null -w '%{http_code}' --max-time 8 "http://$registryAddress/v2/" 2>$null
    if (-not $code) { $code = '000' }
    Write-Host ("    {0,-28} -> {1}" -f $node, $code)
    if ($code -ne '200') { throw "$node cannot reach the registry at $registryAddress" }
}

# --- 3. stamp the address in and roll out -----------------------------------
if (-not $SkipDeploy) {
    # Rewrite the WAYFINDER_IMAGE_SOURCE value in place. Matching the variable
    # rather than a placeholder makes this idempotent, so re-running the script
    # after the registry container has been recreated picks up its new address.
    $rendered = Get-Content $dsPath -Raw
    $pattern = '(?m)^(\s*-\s+name:\s+WAYFINDER_IMAGE_SOURCE\s*\r?\n\s+value:\s*)"[^"]*"'
    if ($rendered -notmatch $pattern) {
        throw "could not find the WAYFINDER_IMAGE_SOURCE env entry in $dsPath"
    }
    $rendered = [regex]::Replace($rendered, $pattern, "`${1}`"$registryAddress`"")
    $rendered | Set-Content -Path $dsPath -NoNewline -Encoding UTF8

    Write-Host "`n==> applying the agent DaemonSet" -ForegroundColor Cyan
    kubectl apply -f $dsPath 2>&1 | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "kubectl apply failed" }
    kubectl -n $Namespace rollout status daemonset/wayfinder-agent --timeout=180s 2>&1 | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "the agent DaemonSet did not roll out" }
}
$pods = Get-AgentPods
if ($pods.Count -eq 0) { throw "no agent pods found in namespace $Namespace" }

Write-Host "`n==> agent pods" -ForegroundColor Cyan
foreach ($node in ($pods.Keys | Sort-Object)) {
    Write-Host ("    {0,-24} {1}" -f $node, $pods[$node])
}

# --- 4. import on the nodes that should have the image ----------------------
foreach ($node in (Get-KindNodes | Sort-Object)) {
    if ($SkipImportOn -contains $node) {
        Write-Host "`n==> SKIPPING import on $node (deliberately left without the image)" -ForegroundColor Yellow
        continue
    }
    $pod = $pods[$node]
    Write-Host "`n==> importing $Reference on $node (pod $pod)" -ForegroundColor Cyan
    $body = '{"reference":"' + $Reference + '","source":"http://' + $registryAddress + '"}'
    try {
        $result = Invoke-Agent -Pod $pod -Method POST -Path '/images' -Body $body -TimeoutSec 120
        Write-Host ("    status={0} digest={1}" -f $result.Status, $result.Json.digest)
        Write-Host ("    bytes_fetched={0} blobs_fetched={1} now_available={2}" -f `
            $result.Json.bytes_fetched, $result.Json.blobs_fetched, $result.Json.now_available)
    } catch {
        Write-Host "    IMPORT FAILED on ${node}: $_" -ForegroundColor Red
    }
}

# --- 5. let peer discovery observe the advertisements -----------------------
Write-Host "`n==> waiting for peer discovery to poll /images" -ForegroundColor Cyan
Start-Sleep -Seconds 14

# --- 6. report each node's own view -----------------------------------------
Write-Host "`n================ LOCAL ADVERTISEMENT (GET /images) ================" -ForegroundColor Cyan
foreach ($node in (Get-KindNodes | Sort-Object)) {
    $pod = $pods[$node]
    try {
        $result = Invoke-Agent -Pod $pod -Path '/images'
        $json = $result.Json
        $count = [int]$json.image_count
        $refs = @(0..($count - 1) | ForEach-Object { $json.images[$_].reference }) -join ', '
        if (-not $refs) { $refs = '(none)' }
        Write-Host ("  {0,-24} image_count={1} complete={2} images={3}" -f $node, $count, $json.complete, $refs)
        for ($i = 0; $i -lt $count; $i++) {
            $img = $json.images[$i]
            Write-Host ("      {0}" -f $img.reference)
            Write-Host ("        digest  = {0}" -f $img.digest)
            Write-Host ("        config  = {0}" -f $img.config_digest)
            Write-Host ("        layers  = {0}" -f (@($img.layer_digests) -join ', '))
            Write-Host ("        complete= {0}" -f $img.complete)
        }
    } catch {
        Write-Host ("  {0,-24} ERROR: {1}" -f $node, $_) -ForegroundColor Red
    }
}

# --- 7. report one node's view of its peers ---------------------------------
Write-Host "`n================ PEER VIEW (GET /peers) ================" -ForegroundColor Cyan
$observer = $pods.Keys | Sort-Object | Select-Object -First 1
foreach ($node in ($pods.Keys | Sort-Object)) {
    $pod = $pods[$node]
    try {
        $result = Invoke-Agent -Pod $pod -Path '/peers'
        Write-Host "`n  observed by ${node}: peer_count=$($result.Json.peer_count)"
        foreach ($peer in @($result.Json.peers)) {
            $claims = @($peer.content_images.PSObject.Properties | ForEach-Object { $_.Name })
            $has = if ($claims.Count -gt 0) { $claims -join ',' } else { 'NO WAYFINDER IMAGES' }
            Write-Host ("    peer={0,-24} health={1,-9} content_images_known={2,-6} {3}" -f `
                $peer.node_name, $peer.health, $peer.content_images_known, $has)
        }
    } catch {
        Write-Host ("  {0,-24} ERROR: {1}" -f $node, $_) -ForegroundColor Red
    }
}

exit 0
