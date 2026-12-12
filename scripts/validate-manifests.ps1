<#
.SYNOPSIS
    Validate the Wayfinder Kubernetes manifests and report which checks ran.

.DESCRIPTION
    Levels of validation:
      1. YAML syntax and document structure
      2. structural assertions (labels, selectors, RBAC, probes, security context,
         ConfigMap, Service, DaemonSet)
      3. kubectl client-side decode, when kubectl is installed

    A live cluster deployment is NOT performed here. Use
    scripts/create-kind-cluster.sh followed by
    `kubectl apply -f deploy/kubernetes/` for a real deployment.

.EXAMPLE
    powershell -ExecutionPolicy Bypass -File scripts/validate-manifests.ps1
#>
[CmdletBinding()]
param(
    [string]$Dir = "deploy/kubernetes",
    [string]$Json = "results/manifest-validation.json",
    [switch]$SkipKubectl,
    [string]$Python = "python"
)

$ErrorActionPreference = "Stop"

$RepoRoot = Split-Path -Parent $PSScriptRoot
Push-Location $RepoRoot
try {
    if (-not (Get-Command $Python -ErrorAction SilentlyContinue)) { throw "$Python is required" }
    & $Python -c "import yaml"
    if ($LASTEXITCODE -ne 0) { throw "PyYAML is required (pip install pyyaml)" }

    $arguments = @((Join-Path $PSScriptRoot "validate-manifests.py"), "--dir", $Dir, "--json", $Json)
    if ($SkipKubectl) { $arguments += "--skip-kubectl" }
    & $Python @arguments
    if ($LASTEXITCODE -ne 0) { throw "manifest validation failed" }

    $kindConfig = Join-Path $PSScriptRoot "kind-config.yaml"
    if (Test-Path $kindConfig) {
        Write-Host ""
        Write-Host "kind cluster config: $kindConfig"
        $check = @'
import sys, yaml
with open(sys.argv[1], encoding="utf-8") as handle:
    config = yaml.safe_load(handle)
nodes = config.get("nodes") or []
roles = [n.get("role") for n in nodes]
print(f"  nodes: {len(nodes)} roles={roles}")
assert nodes, "kind config declares no nodes"
assert len(nodes) >= 2, "a multi-node prototype cluster needs at least two nodes"
print("  ok: kind config parses and declares a multi-node cluster")
'@
        $check | & $Python - $kindConfig
        if ($LASTEXITCODE -ne 0) { throw "kind config validation failed" }
    }
}
finally {
    Pop-Location
}
