$ErrorActionPreference = "Stop"

$namespace = "default"
$pods = @(
    @{ Name = "api-check-worker"; Node = "wayfinder-worker" },
    @{ Name = "api-check-worker2"; Node = "wayfinder-worker2" }
)

Write-Host "`n=== Wayfinder Kubernetes API connectivity test ===" -ForegroundColor Cyan

# Remove only the temporary test pods from the earlier attempts.
kubectl delete pod api-check-worker api-check-worker2 -n $namespace --ignore-not-found --wait=true
if ($LASTEXITCODE -ne 0) { throw "Could not remove old temporary test pods." }

$tempDir = Join-Path $env:TEMP "wayfinder-api-check"
New-Item -ItemType Directory -Path $tempDir -Force | Out-Null

foreach ($item in $pods) {
    $yaml = @"
apiVersion: v1
kind: Pod
metadata:
  name: $($item.Name)
  namespace: $namespace
  labels:
    app: wayfinder-api-connectivity-check
spec:
  nodeName: $($item.Node)
  restartPolicy: Never
  containers:
    - name: curl
      image: curlimages/curl:8.12.1
      command: ["sh", "-c", "sleep 600"]
"@
    $file = Join-Path $tempDir "$($item.Name).yaml"
    Set-Content -Path $file -Value $yaml -Encoding ascii
    kubectl apply -f $file
    if ($LASTEXITCODE -ne 0) { throw "Failed to create $($item.Name)." }
}

foreach ($item in $pods) {
    Write-Host "`nWaiting for $($item.Name) on $($item.Node)..." -ForegroundColor Yellow
    kubectl wait --for=condition=Ready "pod/$($item.Name)" -n $namespace --timeout=180s
    if ($LASTEXITCODE -ne 0) {
        Write-Host "Pod did not become Ready. Details:" -ForegroundColor Red
        kubectl describe pod $item.Name -n $namespace
        throw "Connectivity test cannot continue until $($item.Name) is Ready."
    }
}

$targets = @(
    @{ Label = "Kubernetes service IP (10.96.0.1:443)"; Url = "https://10.96.0.1:443/readyz" },
    @{ Label = "Direct API server (172.18.0.2:6443)"; Url = "https://172.18.0.2:6443/readyz" }
)

foreach ($item in $pods) {
    Write-Host "`n=== Tests from $($item.Node) ===" -ForegroundColor Cyan
    foreach ($target in $targets) {
        Write-Host "`n$($target.Label)" -ForegroundColor Yellow
        kubectl exec $item.Name -n $namespace -- curl -skS --connect-timeout 5 $target.Url
        if ($LASTEXITCODE -ne 0) {
            Write-Host "`nRESULT: FAILED (curl exit code $LASTEXITCODE)" -ForegroundColor Red
        } else {
            Write-Host "`nRESULT: Connection succeeded" -ForegroundColor Green
        }
    }
}

Write-Host "`n=== Test complete ===" -ForegroundColor Cyan
Write-Host "The temporary test pods will now be removed."
kubectl delete pod api-check-worker api-check-worker2 -n $namespace --ignore-not-found --wait=true
if ($LASTEXITCODE -ne 0) {
    Write-Warning "Could not remove one or both temporary pods. Remove them later with: kubectl delete pod api-check-worker api-check-worker2 -n default"
}
Write-Host "`nPlease copy the complete output and send it here."
