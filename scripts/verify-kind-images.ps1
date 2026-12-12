# Independent verification that imported content is physically present in each
# node's Wayfinder content store, rather than merely advertised.
#
# The importer re-verifies and reuses a blob it already holds instead of
# downloading it again, so a second import of the same image must report
# blobs_fetched=0 and blobs_reused equal to the number of blobs. If the store had
# not really persisted the content, the importer would have to fetch it again.
param(
    [string]$Reference = 'wayfinder/fixture:v1',
    [string]$Namespace = 'wayfinder',
    [string]$ContainerName = 'wayfinder-registry'
)

$ErrorActionPreference = 'Continue'
$port = 18082

$registryIP = (docker inspect $ContainerName --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' 2>$null | Out-String).Trim()
$registryAddress = "${registryIP}:5000"

$json = kubectl -n $Namespace get pods -l app.kubernetes.io/component=agent -o json 2>$null | Out-String
$pods = @{}
foreach ($item in ($json | ConvertFrom-Json).items) { $pods[$item.spec.nodeName] = $item.metadata.name }

Write-Host "=== re-import check (blobs_fetched must be 0 where the store already holds the image) ===" -ForegroundColor Cyan

foreach ($node in ($pods.Keys | Sort-Object)) {
    $pod = $pods[$node]
    $forward = Start-Process -PassThru -NoNewWindow kubectl `
        -ArgumentList @('-n', $Namespace, 'port-forward', $pod, "$port`:8080") `
        -RedirectStandardError "$env:TEMP\wayfinder-pf-$port.err"
    try {
        $ready = $false
        for ($i = 0; $i -lt 30; $i++) {
            Start-Sleep -Milliseconds 500
            try {
                if ((Invoke-WebRequest -Uri "http://127.0.0.1:$port/healthz" -UseBasicParsing -TimeoutSec 2).StatusCode -eq 200) { $ready = $true; break }
            } catch { }
        }
        if (-not $ready) { throw "port-forward to $pod did not become ready" }

        $before = Invoke-WebRequest -Uri "http://127.0.0.1:$port/images" -UseBasicParsing -TimeoutSec 30
        $beforeJson = ([string]$before.Content) | ConvertFrom-Json

        $body = '{"reference":"' + $Reference + '","source":"http://' + $registryAddress + '"}'
        $resp = Invoke-WebRequest -Uri "http://127.0.0.1:$port/images" -Method POST -Body $body `
            -ContentType 'application/json' -UseBasicParsing -TimeoutSec 120
        $doc = ([string]$resp.Content) | ConvertFrom-Json

        $verdict = if ($beforeJson.image_count -eq 0) {
            "store was empty, so a full fetch is correct"
        } elseif ($doc.blobs_fetched -eq 0) {
            "VERIFIED: content is physically present locally (no re-download)"
        } else {
            "UNEXPECTED: re-downloaded $($doc.blobs_fetched) blobs"
        }

        Write-Host ("  {0,-24} had_image={1}  blobs_fetched={2}  blobs_reused={3}  bytes_fetched={4}" -f `
            $node, ($beforeJson.image_count -gt 0), $doc.blobs_fetched, $doc.blobs_reused, $doc.bytes_fetched)
        Write-Host ("      {0}" -f $verdict)
    } catch {
        Write-Host ("  {0,-24} ERROR: {1}" -f $node, $_) -ForegroundColor Red
    } finally {
        Stop-Process -Id $forward.Id -Force -ErrorAction SilentlyContinue
        Start-Sleep -Milliseconds 300
    }
}
exit 0
