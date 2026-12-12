[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string[]]$Files,
    [string]$TimestampUrl = ''
)

$ErrorActionPreference = 'Stop'

# Azure Artifact Signing (formerly Trusted Signing) is the approved signing
# path. The old PFX/import flow remains as a fallback for an environment that
# already has a certificate, but it is on hold and must not be the plan for a
# new deployment.
$azureEndpoint      = $env:AZURE_CODE_SIGNING_ENDPOINT
$azureAccount       = $env:AZURE_CODE_SIGNING_ACCOUNT
$azureProfile       = $env:AZURE_CODE_SIGNING_PROFILE
$azureDlib          = $env:AZURE_CODE_SIGNING_DLIB
$azureCorrelationId = $env:AZURE_CODE_SIGNING_CORRELATION_ID

$pfxBase64   = $env:SOFTAFRIQUE_SIGNING_PFX_BASE64
$pfxPassword = $env:SOFTAFRIQUE_SIGNING_PFX_PASSWORD

$azureTimestamp = 'http://timestamp.acs.microsoft.com'
$pfxTimestamp   = 'http://timestamp.digicert.com'

$useAzure = -not [string]::IsNullOrWhiteSpace($azureEndpoint) -or
            -not [string]::IsNullOrWhiteSpace($azureAccount) -or
            -not [string]::IsNullOrWhiteSpace($azureProfile)

function Get-SignTool {
    $signtool = Get-Command signtool.exe -ErrorAction SilentlyContinue |
        Select-Object -First 1 -ExpandProperty Source
    if (-not $signtool) {
        $kits = Join-Path ${env:ProgramFiles(x86)} 'Windows Kits\10\bin'
        if (Test-Path $kits) {
            $signtool = Get-ChildItem -Path $kits -Filter signtool.exe -Recurse -File |
                Where-Object { $_.DirectoryName -match '\\x64$' } |
                Sort-Object -Property FullName -Descending |
                Select-Object -First 1 -ExpandProperty FullName
        }
    }
    if (-not $signtool) {
        throw 'signtool.exe was not found; install the Windows SDK'
    }
    return $signtool
}

function Find-ArtifactSigningDlib {
    foreach ($path in @(
        (Join-Path ${env:ProgramFiles(x86)} 'Microsoft\ArtifactSigningClientTools\bin\x64\Azure.CodeSigning.Dlib.dll'),
        (Join-Path $env:ProgramFiles 'Microsoft\ArtifactSigningClientTools\bin\x64\Azure.CodeSigning.Dlib.dll'),
        (Join-Path $env:LOCALAPPDATA 'Microsoft\MicrosoftArtifactSigningClientTools\Azure.CodeSigning.Dlib.dll')
    )) {
        if ($path -and (Test-Path -LiteralPath $path)) { return $path }
    }

    $roots = @(
        (Join-Path ${env:ProgramFiles(x86)} 'Microsoft'),
        (Join-Path $env:ProgramFiles 'Microsoft'),
        (Join-Path $env:LOCALAPPDATA 'Microsoft')
    ) | Where-Object { $_ -and (Test-Path -LiteralPath $_) }

    $found = foreach ($root in $roots) {
        Get-ChildItem -Path $root -Filter 'Azure.CodeSigning.Dlib.dll' -Recurse -File -ErrorAction SilentlyContinue
    }
    $pick = $found | Where-Object { $_.FullName -match '\\x64\\' } | Select-Object -First 1
    if (-not $pick) { $pick = $found | Select-Object -First 1 }
    if ($pick) { return $pick.FullName }
    return $null
}

if ($useAzure) {
    if ([string]::IsNullOrWhiteSpace($azureEndpoint) -or
        [string]::IsNullOrWhiteSpace($azureAccount) -or
        [string]::IsNullOrWhiteSpace($azureProfile)) {
        throw 'Azure Artifact Signing is partially configured: AZURE_CODE_SIGNING_ENDPOINT, AZURE_CODE_SIGNING_ACCOUNT and AZURE_CODE_SIGNING_PROFILE must all be set.'
    }

    $signtool = Get-SignTool
    $dlib = if ($azureDlib) { $azureDlib } else { Find-ArtifactSigningDlib }
    if (-not $dlib -or -not (Test-Path -LiteralPath $dlib)) {
        throw 'the Azure Artifact Signing dlib was not found; install Microsoft.Azure.ArtifactSigningClientTools or set AZURE_CODE_SIGNING_DLIB to Azure.CodeSigning.Dlib.dll'
    }
    if ([string]::IsNullOrWhiteSpace($TimestampUrl)) { $TimestampUrl = $azureTimestamp }

    $tempDir = if ($env:RUNNER_TEMP) { $env:RUNNER_TEMP } else { [IO.Path]::GetTempPath() }
    $metadataPath = Join-Path $tempDir ("softafrique-signing-{0}.json" -f [guid]::NewGuid().ToString('N'))

    $metadata = [ordered]@{
        Endpoint               = $azureEndpoint
        CodeSigningAccountName = $azureAccount
        CertificateProfileName = $azureProfile
    }
    if (-not [string]::IsNullOrWhiteSpace($azureCorrelationId)) {
        $metadata.CorrelationId = $azureCorrelationId
    }

    try {
        $metadata | ConvertTo-Json -Compress | Set-Content -Path $metadataPath -Encoding ascii
        foreach ($file in $Files) {
            $path = (Resolve-Path -LiteralPath $file).Path
            & $signtool sign /v /debug /fd SHA256 /tr $TimestampUrl /td SHA256 `
                /dlib $dlib /dmdf $metadataPath $path
            if ($LASTEXITCODE -ne 0) {
                throw "signtool sign failed for $path with exit code $LASTEXITCODE"
            }
            & $signtool verify /pa /v $path
            if ($LASTEXITCODE -ne 0) {
                throw "signtool verify failed for $path with exit code $LASTEXITCODE"
            }
            Write-Host "signed and verified $path with Azure Artifact Signing"
        }
    }
    finally {
        Remove-Item -LiteralPath $metadataPath -Force -ErrorAction SilentlyContinue
    }
    exit 0
}

# Legacy PFX fallback. Kept for an environment that already has a certificate;
# the approved path is Azure Artifact Signing above.
if ([string]::IsNullOrWhiteSpace($pfxBase64)) {
    Write-Host 'signing skipped: no Azure Artifact Signing account and no SOFTAFRIQUE_SIGNING_PFX_BASE64 are configured'
    exit 0
}
if ([string]::IsNullOrWhiteSpace($pfxPassword)) {
    throw 'SOFTAFRIQUE_SIGNING_PFX_BASE64 is set but SOFTAFRIQUE_SIGNING_PFX_PASSWORD is not'
}
if ([string]::IsNullOrWhiteSpace($TimestampUrl)) { $TimestampUrl = $pfxTimestamp }

$signtool = Get-SignTool
$pfxBase64 = $pfxBase64 -replace '\s', ''
$tempDir = if ($env:RUNNER_TEMP) { $env:RUNNER_TEMP } else { [IO.Path]::GetTempPath() }
$pfxPath = Join-Path $tempDir ("softafrique-signing-{0}.pfx" -f [guid]::NewGuid().ToString('N'))
$thumbprint = $null

try {
    [IO.File]::WriteAllBytes($pfxPath, [Convert]::FromBase64String($pfxBase64))
    $securePassword = ConvertTo-SecureString -String $pfxPassword -AsPlainText -Force
    $imported = @(Import-PfxCertificate -FilePath $pfxPath -CertStoreLocation Cert:\CurrentUser\My -Password $securePassword) |
        Where-Object { $_.HasPrivateKey } |
        Select-Object -First 1
    if (-not $imported) {
        throw 'the imported signing certificate has no private key'
    }
    $thumbprint = $imported.Thumbprint

    foreach ($file in $Files) {
        $path = (Resolve-Path -LiteralPath $file).Path
        & $signtool sign /fd SHA256 /tr $TimestampUrl /td SHA256 /sha1 $thumbprint $path
        if ($LASTEXITCODE -ne 0) {
            throw "signtool sign failed for $path with exit code $LASTEXITCODE"
        }
        & $signtool verify /pa /v $path
        if ($LASTEXITCODE -ne 0) {
            throw "signtool verify failed for $path with exit code $LASTEXITCODE"
        }
        Write-Host "signed and verified $path"
    }
}
finally {
    if ($thumbprint) {
        Remove-Item -LiteralPath "Cert:\CurrentUser\My\$thumbprint" -Force -ErrorAction SilentlyContinue
    }
    Remove-Item -LiteralPath $pfxPath -Force -ErrorAction SilentlyContinue
}
