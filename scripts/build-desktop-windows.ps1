param([switch]$SignRelease)
$ErrorActionPreference = 'Stop'
& "$PSScriptRoot/../windows/build.ps1"
if ($LASTEXITCODE) { throw 'Core build failed' }
$project = (Resolve-Path "$PSScriptRoot/..").Path
Push-Location "$project/core"
try {
    go build -trimpath -ldflags='-s -w' -o "$project/windows/v6service.exe" ./cmd/v6service
    if ($LASTEXITCODE) { throw 'Service build failed' }
} finally { Pop-Location }
$env:TAURI_V6ONLY_WINDOWS_DIR = Join-Path $project 'windows'
Push-Location "$project/desktop"
$cert = $null
try {
    npm ci
    if ($LASTEXITCODE) { throw 'npm failed' }
    $options = @('build', '--bundles', 'msi', '--verbose')
    if ($SignRelease) {
        if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted') {
            throw 'Use the Windows release workflow on a disposable GitHub runner'
        }
        $version = (Get-Content "$project/VERSION" -Raw).Trim()
        $out = New-Item -ItemType Directory -Force "$project/build/windows-release"
        # The release key never leaves this runner. GitHub attests the signed MSI and public certificate.
        $params = @{
            Type = 'CodeSigningCert'
            Subject = "CN=V6Only Project $version (Self-Signed)"
            CertStoreLocation = 'Cert:\CurrentUser\My'
            KeyAlgorithm = 'RSA'
            KeyLength = 3072
            HashAlgorithm = 'SHA256'
            KeyExportPolicy = 'NonExportable'
            NotAfter = (Get-Date).AddYears(2)
        }
        $cert = New-SelfSignedCertificate @params
        $env:V6ONLY_SIGNING_ID = $cert.Thumbprint
        Export-Certificate -Cert $cert -FilePath "$out/V6Only-$version-Windows.cer" | Out-Null
        $hook = Join-Path $PSScriptRoot 'sign-windows.ps1'
        foreach ($binary in 'v6core.exe','v6service.exe') {
            & $hook "$project/windows/$binary"
        }
        $config = "$project/build/tauri-sign.json"
        $command = @{cmd='pwsh'; args=@('-NoProfile','-NonInteractive','-File',$hook,'%1')}
        @{bundle=@{windows=@{signCommand=$command}}} | ConvertTo-Json -Depth 8 | Set-Content $config -Encoding utf8NoBOM
        $options += @('--config', $config)
    }
    npm run tauri -- @options
    if ($LASTEXITCODE) {
        $candle = Join-Path $env:LOCALAPPDATA 'tauri/WixTools314/candle.exe'
        if (Test-Path $candle) { & $candle -arch x64 -out "$project/build/service-test.wixobj" "$project/desktop/src-tauri/wix/service.wxs" }
        throw 'Tauri MSI build failed'
    }
    if ($SignRelease) {
        $msi = Get-Item "src-tauri/target/release/bundle/msi/V6Only_${version}_x64_en-US.msi"
        Copy-Item $msi.FullName "$out/V6Only-$version-Windows-x64.msi"
    }
} finally {
    Pop-Location
    if ($cert) {
        Remove-Item "Cert:\CurrentUser\My\$($cert.Thumbprint)" -DeleteKey
        Remove-Item Env:\V6ONLY_SIGNING_ID
    }
}
