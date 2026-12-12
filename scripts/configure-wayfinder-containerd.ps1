# Wire every Kind node's containerd to that node's own Wayfinder agent.
#
# This is the whole containerd integration, and it is deliberately the standard
# mirror mechanism rather than a plugin:
#
#   * The agent on node N serves that node's verified Wayfinder content over the
#     OCI distribution protocol at 127.0.0.1:8080, because it shares the node's
#     network namespace (hostNetwork) and the agent binds the node's loopback.
#   * A stable name, wayfinder.local, is mapped to 127.0.0.1 in the node's
#     /etc/hosts, so the reference a workload writes does not contain a node IP
#     that changes whenever Kind is recreated.
#   * containerd is given certs.d/wayfinder.local:8080/hosts.toml. It resolves
#     the reference's registry host, so "wayfinder.local:8080/<repo>:<tag>" is
#     fetched from the local agent, which triggers Wayfinder peer selection on a
#     cache miss.
#
# Wayfinder is therefore an intermediary registry/mirror, NOT a CRI interceptor:
# a workload must name the wayfinder.local host to be routed through Wayfinder.
# Images requested from any other registry go straight to that registry.
#
# The script is idempotent and safe to re-run.
param(
    [string]$Cluster = 'wayfinder',
    [string]$AgentPort = '8080',
    [string]$RegistryHost = 'wayfinder.local',
    [switch]$IncludeUpstreamFallback
)

$ErrorActionPreference = 'Continue'

function Get-KindNodes {
    $names = docker ps --filter "label=io.x-k8s.kind.cluster=$Cluster" --format '{{.Names}}' 2>$null
    if (-not $names) { throw "no nodes found for kind cluster '$Cluster'" }
    return @($names | ForEach-Object { $_.ToString().Trim() } | Where-Object { $_ })
}

function Get-NodeIP {
    param([string]$Node)
    return (docker inspect $Node --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' 2>$null | Out-String).Trim()
}

$nodes = Get-KindNodes
$registry = "${RegistryHost}:$AgentPort"
$hostsToml = @"
# Wayfinder, as a local read-only OCI mirror on this node.
#
# Resolution order:
#   1. the Wayfinder agent on this node, at loopback, which on a cache miss runs
#      the existing peer-selection engine and fetches from the best available
#      Wayfinder peer, verifying every blob by SHA-256;
#   2. only if WAYFINDER_INCLUDE_UPSTREAM is requested, the real upstream
#      registry, so an image no peer holds still resolves.
#
# "server" and the host key below must agree: the host key is what containerd
# matches a request against.
server = "http://127.0.0.1:$AgentPort"

[host."http://127.0.0.1:$AgentPort"]
  capabilities = ["pull", "resolve"]
"@

if ($IncludeUpstreamFallback) {
    $hostsToml += @"

# Upstream fallback, tried only when the local Wayfinder agent cannot supply the
# image. This is what makes an image that no peer holds still pullable.
[host."https://registry-1.docker.io"]
  capabilities = ["pull", "resolve"]
"@
}

Write-Host "=== configuring containerd on each Kind node ===" -ForegroundColor Cyan
Write-Host "  wayfinder reference host : $registry"
Write-Host "  nodes                    : $($nodes -join ', ')"
Write-Host "  upstream fallback        : $IncludeUpstreamFallback"
Write-Host ""

$snippet = @'


# --- Wayfinder: serve this node's verified content to containerd -----------
# Per-host registry settings live in certs.d/<host>:<port>/hosts.toml, which
# containerd 2.x only reads when config_path is set. The block below sets it, and
# is appended at most once.
[plugins."io.containerd.cri.v1.images".registry]
  config_path = "/etc/containerd/certs.d"
'@

foreach ($node in $nodes) {
    $ip = Get-NodeIP -Node $node
    Write-Host "==> $node ($ip)"

    # 1. Give the stable name a loopback address. containerd resolves the
    #    reference's registry host itself, so this is what makes a portable
    #    reference work.
    $existing = (docker exec $node cat /etc/hosts 2>&1 | Out-String)
    if ($existing -notmatch [regex]::Escape($RegistryHost)) {
        "127.0.0.1 $RegistryHost" | docker exec -i $node sh -c "cat >> /etc/hosts"
        Write-Host "    /etc/hosts: added 127.0.0.1 $RegistryHost"
    } else {
        Write-Host "    /etc/hosts: $RegistryHost already present"
    }

    # 2. The per-host registry configuration.
    $certsDir = "/etc/containerd/certs.d/$registry"
    docker exec $node mkdir -p $certsDir 2>&1 | Out-Null
    $hostsToml | docker exec -i $node sh -c "cat > $certsDir/hosts.toml"
    docker exec $node chmod 644 "$certsDir/hosts.toml" 2>&1 | Out-Null
    Write-Host "    wrote $certsDir/hosts.toml"

    # 3. config_path, appended only once so re-running is safe.
    #
    #    The check runs inside the node's shell, as one quoted command, because
    #    PowerShell does not quote arguments passed to native commands: a pattern
    #    containing a double quote gets mangled, the check silently fails, and a
    #    second copy of the table is appended. A duplicate table makes containerd
    #    refuse to start with "table registry already exists", which takes the
    #    whole node down. The marker is chosen to contain no quotes at all.
    docker exec $node sh -c 'grep -q certs.d /etc/containerd/config.toml' 2>$null | Out-Null
    $already = ($LASTEXITCODE -eq 0)
    if ($already) {
        Write-Host "    config.toml already patched"
    } else {
        if (-not (docker exec $node test -f /etc/containerd/config.toml.wayfinder-backup 2>$null)) {
            docker exec $node cp /etc/containerd/config.toml /etc/containerd/config.toml.wayfinder-backup 2>&1 | Out-Null
            Write-Host "    backed up config.toml"
        }
        $snippet | docker exec -i $node sh -c 'cat >> /etc/containerd/config.toml'
        Write-Host "    appended config_path"
    }

    # 4. Restart so the configuration takes effect, then wait for it to settle.
    #    A fixed sleep is not enough: after a configuration change containerd
    #    can spend several seconds in "activating" before systemd reports it
    #    active, and treating that as a failure would abort the whole run.
    docker exec $node systemctl restart containerd 2>&1 | Out-Null
    $state = ''
    for ($attempt = 0; $attempt -lt 30; $attempt++) {
        Start-Sleep -Seconds 2
        $state = (docker exec $node systemctl is-active containerd 2>&1 | Out-String).Trim()
        if ($state -eq 'active') { break }
    }
    Write-Host "    containerd: $state"
    if ($state -ne 'active') {
        $errors = (docker exec $node journalctl -u containerd --no-pager -n 5 2>&1 | Out-String).Trim()
        throw "containerd is not active on ${node}:`n$errors"
    }
}

Write-Host ""
Write-Host "=== verification ===" -ForegroundColor Cyan
foreach ($node in $nodes) {
    # The agent must be answering the OCI API on loopback.
    $api = docker exec $node curl -sS -o /dev/null -w '%{http_code}' --max-time 8 "http://127.0.0.1:$AgentPort/v2/" 2>$null
    if (-not $api) { $api = '000' }
    # And the stable name must resolve to that loopback address.
    $resolves = (docker exec $node getent hosts $RegistryHost 2>&1 | Out-String).Trim()
    Write-Host ("  {0,-26} agent /v2/ -> {1}   {2} -> {3}" -f $node, $api, $RegistryHost, $resolves)
    if ($api -ne '200') { throw "the agent is not serving the OCI API on $node" }
}

Write-Host ""
Write-Host "Done. A workload pulls through Wayfinder by naming the host:" -ForegroundColor Green
Write-Host "  image: $registry/<repository>:<tag>" -ForegroundColor Green
Write-Host "Nothing calls /select-peer or /pull-image; containerd's normal pull" -ForegroundColor Green
Write-Host "reaches peer selection because the agent satisfies the miss itself." -ForegroundColor Green
exit 0
