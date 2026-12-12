param(
    [string]$Output = "test-image.bin",
    [int]$SizeMB = 10
)

$ErrorActionPreference = "Stop"

if ($SizeMB -le 0) {
    throw "SizeMB must be greater than zero"
}

$bytes = New-Object byte[] (1MB)
$rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()

try {
    $stream = [System.IO.File]::Open(
        $Output,
        [System.IO.FileMode]::Create,
        [System.IO.FileAccess]::Write
    )

    try {
        for ($i = 0; $i -lt $SizeMB; $i++) {
            $rng.GetBytes($bytes)
            $stream.Write($bytes, 0, $bytes.Length)
        }
    }
    finally {
        $stream.Dispose()
    }
}
finally {
    $rng.Dispose()
}

Get-FileHash -Algorithm SHA256 $Output
Get-Item $Output | Select-Object FullName, Length