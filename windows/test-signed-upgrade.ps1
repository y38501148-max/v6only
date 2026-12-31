$ErrorActionPreference = 'Stop'
if ($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted') {
    throw 'Disposable GitHub Windows VM required'
}
$repo = (Resolve-Path "$PSScriptRoot/..").Path
$version = (Get-Content "$repo/VERSION" -Raw).Trim()
$dir = Join-Path $repo 'build\windows-release'
$msi = Join-Path $dir "V6Only-$version-Windows-x64.msi"
$cer = Join-Path $dir "V6Only-$version-Windows.cer"
$old = Join-Path $env:RUNNER_TEMP 'V6Only-2.3.0-Windows-x64.msi'
$logs = New-Item -ItemType Directory -Force "$repo/build/msi-test"
$desktop = Join-Path $env:ProgramFiles 'V6Only Upgrade Test'
$service = Join-Path $env:ProgramFiles 'V6Only Service'
function Invoke-TestMsi($path, $stage, $operation='/i') {
    $package = (Get-Item -LiteralPath $path).FullName
    $log = Join-Path $logs.FullName "$stage.log"
    $arguments = '{0} "{1}" /qn /norestart /L*V "{2}"' -f $operation,$package,$log
    if ($operation -eq '/i') { $arguments += ' INSTALLDIR="' + $desktop + '"' }
    $proc = Start-Process msiexec.exe -ArgumentList $arguments -PassThru -Wait
    if ($proc.ExitCode -notin 0,3010) {
        Get-Content -LiteralPath $log -Tail 15 -ErrorAction SilentlyContinue
        throw "MSI $stage failed with $($proc.ExitCode)"
    }
}
function Test-ReleaseSignature($file) {
    $signature = Get-AuthenticodeSignature -LiteralPath $file
    if ($signature.Status -ne 'Valid' -or $signature.SignerCertificate.Thumbprint -ne $cert.Thumbprint -or !$signature.TimeStamperCertificate) {
        throw "Invalid signature or timestamp for $file ($($signature.StatusMessage))"
    }
    Write-Host "PASS signed $file by $($signature.SignerCertificate.Subject), timestamp by $($signature.TimeStamperCertificate.Subject)"
}
Invoke-WebRequest -Uri 'https://github.com/y38501148-max/v6only/releases/download/v2.3.0/V6Only-2.3.0-Windows-x64.msi' -OutFile $old -MaximumRetryCount 3
if ((Get-FileHash $old).Hash -ne 'f946c29588b1e6eb030b0d604073a2a63224c931120c9a2ceaf48146b2b32843') {
    throw 'Unexpected 2.3.0 release digest'
}
if (Get-Service V6Only -ErrorAction SilentlyContinue) { throw 'Expected a clean Windows runner' }
Invoke-TestMsi $old 'install-230'
if (!(Test-Path "$desktop\v6service.exe")) { throw 'Expected old service in desktop directory' }
# Exercise the real upgrade without adding a trust exception to the installer.
Invoke-TestMsi $msi 'upgrade-signed'
try {
    $entry = @(Get-ItemProperty 'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall\*' | Where-Object DisplayName -eq 'V6Only')
    if ($entry.Count -ne 1 -or $entry[0].DisplayVersion -ne $version) { throw 'Unexpected installed product version' }
    $svc = Get-CimInstance Win32_Service -Filter "Name='V6Only'"
    if ($svc.State -ne 'Running' -or (Get-Process -Id $svc.ProcessId).Path -ne "$service\v6service.exe") {
        throw 'Service did not move to Program Files'
    }
    if ((Test-Path "$desktop\v6service.exe") -or (Test-Path "$desktop\windows\v6core.exe")) { throw 'Stale service or core' }
    # Validate Authenticode against the release certificate only in this disposable runner.
    # Neither the MSI nor any installed program changes the user's certificate store.
    $cert = Import-Certificate -FilePath $cer -CertStoreLocation Cert:\LocalMachine\Root
    try {
        Test-ReleaseSignature $msi
        Test-ReleaseSignature "$desktop\v6only-desktop.exe"
        Test-ReleaseSignature "$service\v6service.exe"
        Test-ReleaseSignature "$service\windows\v6core.exe"
    } finally {
        Remove-Item "Cert:\LocalMachine\Root\$($cert.Thumbprint)"
    }
} finally {
    Invoke-TestMsi $msi 'upgrade-remove' '/x'
}
if (Get-Service V6Only -ErrorAction SilentlyContinue) { throw 'Upgrade uninstall left a service' }
Write-Host "PASS 2.3.0 -> $version, verified four timestamped Authenticode signatures and removed test trust"
