# Tauri invokes this hook after patching the main exe and again on the final MSI.
param([Parameter(Mandatory)][string]$Path)
$ErrorActionPreference = 'Stop'
if ($env:RUNNER_ENVIRONMENT -ne 'github-hosted' -or !$env:V6ONLY_SIGNING_ID) {
    throw 'Missing release signing context'
}
$file = Get-Item -LiteralPath $Path
# Tauri also offers its temporary WiX extension DLLs. Do not re-sign vendor files.
if ($file.Extension -eq '.dll') { return }
if ($file.Name -notin @('v6service.exe', 'v6core.exe', 'v6only-desktop.exe') -and $file.Name -notlike 'V6Only_*.msi') {
    throw "Unexpected signing target $file"
}
$tool = Get-ChildItem "${env:ProgramFiles(x86)}\Windows Kits\10\bin\*\x64\signtool.exe" |
    Sort-Object FullName -Descending | Select-Object -First 1 -ExpandProperty FullName
if (!$tool) { throw 'Windows SDK SignTool is missing' }
& $tool sign /sha1 $env:V6ONLY_SIGNING_ID /fd SHA256 /d V6Only $file.FullName
if ($LASTEXITCODE) { throw "Signing $file failed" }
foreach ($tsa in 'http://timestamp.digicert.com','http://timestamp.sectigo.com','http://timestamp.digicert.com') {
    & $tool timestamp /tr $tsa /td SHA256 $file.FullName
    if ($LASTEXITCODE -eq 0) { return }
    Start-Sleep -Seconds 3
}
throw "No trusted timestamp for $file"
