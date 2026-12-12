<#
.SYNOPSIS
    Brings up the Wayfinder OCI registry on the Kind network and points every
    node's containerd at it, then proves a real image pull through it.

.DESCRIPTION
    This is Checkpoint 1 of the MVP: Kind node -> containerd -> Wayfinder OCI
    registry -> wayfinder/fixture:v1.

    It is the PowerShell counterpart of scripts/build-registry-image.sh and
    scripts/configure-kind-registry.sh, matching the .sh/.ps1 pairing already
    used by scripts/run-benchmark.* and scripts/run-dynamic-experiment.*.

    Two containerd facts this depends on, both verified against containerd 2.3.4:
      * Per-host registry settings live in certs.d/<host>:<port>/hosts.toml.
      * containerd 2.x only reads that directory when
        plugins."io.containerd.cri.v1.images".registry.config_path is set, and
        that value is empty by default in 2.x. It is set explicitly here.

    The registry runs as a container on the "kind" network rather than as a host
    process, because each Kind node has its own network namespace: a registry on
    127.0.0.1 is invisible from the nodes, and on Docker Desktop the bridge
    gateway 172.18.0.1 is not reachable from the Windows host either.

.PARAMETER ImageTag
    Tag for the locally built registry image.

.PARAMETER SkipBuild
    Reuse the existing registry image and only (re)configure containerd.

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts/setup-kind-registry.ps1
#>
[CmdletBinding()]
param(
    [string]$ImageTag      = 'wayfinder-registry:dev',
    [string]$ContainerName = 'wayfinder-registry',
    [int]$Port             = 5000,
    [string]$Image         = '',
    [switch]$SkipBuild
)

# This script shells out to docker, kubectl and systemctl constantly. Several of
# those write progress to stderr and some fail harmlessly (for example "docker rm"
# on a container that does not exist yet), so errors are not promoted to
# terminating here. Every step that actually matters checks $LASTEXITCODE and
# throws explicitly instead.
$ErrorActionPreference = 'Continue'

$repoRoot    = Split-Path -Parent $PSScriptRoot
$registryHost = "$ContainerName`:$Port"
if (-not $Image) { $Image = "$registryHost/wayfinder/fixture:v1" }

function Get-KindNodes {
    $names = docker ps --filter 'label=io.x-k8s.kind.cluster' --format '{{.Names}}' 2>$null
    if (-not $names) {
        throw "No Kind nodes found. Is Docker Desktop running and the 'wayfinder' cluster up?"
    }
    return @($names | ForEach-Object { $_.ToString().Trim() } | Where-Object { $_ })
}

Write-Host "==> Kind nodes: $((Get-KindNodes) -join ', ')" -ForegroundColor Cyan

# ---------------------------------------------------------------------------
# 1. Build the registry image
# ---------------------------------------------------------------------------
if (-not $SkipBuild) {
    Write-Host "`n==> cross-compiling the registry for linux/amd64" -ForegroundColor Cyan
    Push-Location $repoRoot
    try {
        # A static binary lets the image use FROM scratch, so this pulls no base
        # image. Restore the caller's environment afterwards.
        $prevCGO = $env:CGO_ENABLED; $prevOS = $env:GOOS; $prevArch = $env:GOARCH
        try {
            $env:CGO_ENABLED = '0'; $env:GOOS = 'linux'; $env:GOARCH = 'amd64'
            & go build -trimpath -ldflags='-s -w' -o 'wayfinder-registry' './cmd/wayfinder-registry'
            if ($LASTEXITCODE -ne 0) { throw "go build failed with exit code $LASTEXITCODE" }
        } finally {
            $env:CGO_ENABLED = $prevCGO; $env:GOOS = $prevOS; $env:GOARCH = $prevArch
        }

        Write-Host "==> building $ImageTag (FROM scratch, no base image pulled)"
        & docker build -f 'cmd/wayfinder-registry/Dockerfile' -t $ImageTag '.'
        if ($LASTEXITCODE -ne 0) { throw "docker build failed with exit code $LASTEXITCODE" }
    } finally {
        Pop-Location
    }
}

# ---------------------------------------------------------------------------
# 2. Run the registry on the kind network
# ---------------------------------------------------------------------------
Write-Host "`n==> restarting $ContainerName on the kind network" -ForegroundColor Cyan
& docker rm -f $ContainerName 2>&1 | Out-Null
& docker run -d --name $ContainerName --network kind --restart unless-stopped $ImageTag `
    -listen "0.0.0.0:$Port" -root '/var/lib/wayfinder/content' -seed-fixture -verbose | Out-Null
if ($LASTEXITCODE -ne 0) { throw "docker run failed with exit code $LASTEXITCODE" }

Write-Host "==> waiting for the registry to bind"
$ready = $false
for ($i = 0; $i -lt 30; $i++) {
    Start-Sleep -Seconds 1
    if ((docker logs $ContainerName 2>&1) -match 'registry listening') { $ready = $true; break }
}
if (-not $ready) { throw "The registry did not report that it bound. Logs: $(docker logs $ContainerName 2>&1)" }
(docker logs $ContainerName 2>&1) | Select-String 'registry listening|seeded|available image' | ForEach-Object { Write-Host "    $_" }

# ---------------------------------------------------------------------------
# 3. Prove reachability from every node before touching containerd
# ---------------------------------------------------------------------------
# A failure here is the single most common cause of a "connection refused"
# pull, so it is checked separately from the pull itself.
Write-Host "`n==> reachability from each kind node" -ForegroundColor Cyan
foreach ($node in (Get-KindNodes)) {
    $code = docker exec $node curl -sS -o /dev/null -w '%{http_code}' --max-time 8 "http://$registryHost/v2/" 2>$null
    if (-not $code) { $code = '000' }
    Write-Host ("    {0,-28} http://{1}/v2/ -> {2}" -f $node, $registryHost, $code)
    if ($code -ne '200') { throw "$node cannot reach the registry at $registryHost" }
}

# ---------------------------------------------------------------------------
# 4. Configure containerd on every node
# ---------------------------------------------------------------------------
$hostsToml = @"
# Wayfinder OCI registry, configured as a read-only local mirror.
#
# The registry runs as a container on the Kind Docker network, so it is
# addressed by container name rather than 127.0.0.1. Each Kind node has its own
# network namespace: a registry bound on one node's loopback is invisible from
# the others, and 127.0.0.1 inside a container is that container alone.
#
# "server" and the host key must agree, because the host key is what containerd
# matches the request against.
server = "http://$registryHost"

[host."http://$registryHost"]
  # "pull" and "resolve" are all a node needs to consume images. "push" is
  # deliberately absent: this registry is read-only.
  capabilities = ["pull", "resolve"]
"@

$configSnippet = @'


# --- Wayfinder OCI registry (MVP: read-only local mirror) -----------------
# The Wayfinder registry is reached by container name on the Kind Docker
# network. Per-host settings live in certs.d/<host>:<port>/hosts.toml, which
# containerd only reads when config_path is set. containerd 2.x does not default
# it, so it is set explicitly here.
[plugins."io.containerd.cri.v1.images".registry]
  config_path = "/etc/containerd/certs.d"
'@

$certsDir  = "/etc/containerd/certs.d/$registryHost"
$backup    = '/etc/containerd/config.toml.wayfinder-backup'

Write-Host "`n==> configuring containerd on every node" -ForegroundColor Cyan
foreach ($node in (Get-KindNodes)) {
    Write-Host "    $node"

    docker exec $node test -f $backup 2>$null
    if ($LASTEXITCODE -ne 0) {
        docker exec $node cp /etc/containerd/config.toml $backup | Out-Null
        Write-Host "        backed up config.toml -> $backup"
    }

    docker exec $node mkdir -p $certsDir | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "could not create $certsDir on $node" }
    # Piping over stdin keeps every path inside the node, which avoids Git Bash
    # and WSL rewriting /etc/... into a Windows path.
    $hostsToml | docker exec -i $node sh -c "cat > $certsDir/hosts.toml"
    if ($LASTEXITCODE -ne 0) { throw "could not write hosts.toml on $node" }
    docker exec $node chmod 644 "$certsDir/hosts.toml" | Out-Null

    # Append only once, so re-running this script is safe.
    #
    # The check runs inside the node rather than as a separate "docker exec grep"
    # call. PowerShell does not quote arguments passed to native commands, so an
    # embedded double quote or a pattern containing spaces gets mangled or split,
    # the check silently fails, and a second copy of the TOML table is appended.
    # A duplicate table makes containerd refuse to start, so this is done as one
    # atomic shell command with a quote-free, space-free marker ("certs.d").
    $outcome = ($configSnippet | docker exec -i $node sh -c 'if grep -q certs.d /etc/containerd/config.toml; then echo ALREADY_PRESENT; else cat >> /etc/containerd/config.toml && echo APPENDED; fi' 2>&1 | Out-String)
    if ($outcome -match 'APPENDED') {
        Write-Host '        appended config_path to config.toml'
    } elseif ($outcome -match 'ALREADY_PRESENT') {
        Write-Host '        config.toml already patched, skipping append'
    } else {
        throw "could not update config.toml on ${node}: $outcome"
    }

    docker exec $node systemctl restart containerd | Out-Null
    if ($LASTEXITCODE -ne 0) { throw "could not restart containerd on $node" }
    Start-Sleep -Seconds 6
    $state = (docker exec $node systemctl is-active containerd 2>&1 | Out-String).Trim()
    Write-Host "        containerd: $state"
    if ($state -ne 'active') { throw "containerd is not active on $node" }

    # Single-quoted PowerShell string, so the double quotes reach the shell
    # untouched. A backslash-escaped quote would not work here: PowerShell does
    # not treat \" as an escape.
    $line = (docker exec $node sh -c 'containerd config dump 2>/dev/null | grep -A1 "cri.v1.images.*registry" | tail -1' 2>$null | Out-String).Trim()
    Write-Host "        effective: $line"
}

# ---------------------------------------------------------------------------
# 5. Cold pull on every node
# ---------------------------------------------------------------------------
# Deleting the blobs as well as the image reference is what forces a real
# network fetch. Without it the pull short-circuits on containerd's local
# content store, never contacts the registry, and the test passes without
# proving anything.
Write-Host "`n==> cold pull on every node (image and blobs deleted first)" -ForegroundColor Cyan
$seedLine = (docker logs $ContainerName 2>&1 | Select-String 'seeded deterministic fixture image' | Select-Object -Last 1)
$digests = @()
if ($seedLine) {
    # The log line carries manifest_digest, config_digest and layer_digests. All
    # three must be deleted, otherwise part of the image is still cached and the
    # pull short-circuits instead of contacting the registry.
    if ($seedLine.Line -match '"manifest_digest":"([^"]+)"') { $digests += $Matches[1] }
    if ($seedLine.Line -match '"config_digest":"([^"]+)"')  { $digests += $Matches[1] }
    if ($seedLine.Line -match '"layer_digests":"([^"]+)"') { $digests += ($Matches[1] -split ',') }
}
if ($digests.Count -lt 3) {
    throw "Expected a manifest, a config and a layer digest from the registry log, got: $($digests -join ' ')"
}
Write-Host "    deleting digests: $($digests -join ' ')"

foreach ($node in (Get-KindNodes)) {
    docker exec $node crictl rmi $Image 2>&1 | Out-Null
    foreach ($d in $digests) { docker exec $node sh -c "ctr -n k8s.io content rm $d" 2>&1 | Out-Null }
    $raw = docker exec $node crictl pull $Image 2>&1 | Out-String
    $result = $raw.Trim()
    Write-Host ("    {0,-28} {1}" -f $node, $result)
    if ($result -notmatch 'sha256:[0-9a-f]{64}') {
        throw "pull did not report an image digest on ${node}: $result"
    }
}

# ---------------------------------------------------------------------------
# 6. Show what Wayfinder actually served
# ---------------------------------------------------------------------------
Write-Host "`n==> what the Wayfinder registry actually served" -ForegroundColor Cyan
$served = docker logs $ContainerName 2>&1 | Select-String 'served content' | Select-Object -Last 9
foreach ($s in $served) { Write-Host "    $($s.Line)" }

Write-Host "`nDone. The image reference is: $Image" -ForegroundColor Green
Write-Host "To run it as a pod:  kubectl apply -f deploy/mvp/fixture-pull-proof.yaml" -ForegroundColor Green

# Exit explicitly: without this the process inherits $LASTEXITCODE from the last
# native command, several of which legitimately fail harmlessly.
exit 0
