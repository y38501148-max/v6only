$ErrorActionPreference='Stop'
if($env:GITHUB_ACTIONS -ne 'true' -or $env:RUNNER_ENVIRONMENT -ne 'github-hosted'){throw 'Disposable GitHub Windows VM required'}
$out=Join-Path $PSScriptRoot '../build/msi-test';New-Item -ItemType Directory -Force $out|Out-Null
$msi=Get-ChildItem "$PSScriptRoot/../desktop/src-tauri/target/release/bundle/msi/*.msi"|Select-Object -First 1
if(!$msi){throw 'No MSI generated'}
$baselineIndexes=@((Get-NetAdapter|Where-Object HardwareInterface).ifIndex)
$baseline=@(Get-DnsClientServerAddress|Where-Object InterfaceIndex -in $baselineIndexes|Select-Object InterfaceIndex,AddressFamily,ServerAddresses)|ConvertTo-Json -Depth 5 -Compress
$baseline | Set-Content "$out/baseline.json"
Remove-Item "$out/watchdog.done","$out/watchdog-restored.flag" -ErrorAction SilentlyContinue
$watchdog=Start-Process powershell.exe -ArgumentList "-NoProfile -ExecutionPolicy Bypass -File `"$PSScriptRoot/test-msi-watchdog.ps1`" -Out `"$out`"" -WindowStyle Hidden -PassThru
function RPCOnce($request){
 $pipe=[IO.Pipes.NamedPipeClientStream]::new('.','v6only-desktop',[IO.Pipes.PipeDirection]::InOut)
 try{$pipe.Connect(10000);$writer=[IO.StreamWriter]::new($pipe,[Text.UTF8Encoding]::new($false),4096,$true);$writer.AutoFlush=$true;$writer.WriteLine(($request|ConvertTo-Json -Compress));$reader=[IO.StreamReader]::new($pipe);$reply=$reader.ReadLine()|ConvertFrom-Json;if(!$reply.ok){throw $reply.error};return $reply.data}finally{$pipe.Dispose()}
}
# Match the desktop's bounded retry when the watcher owns the network operation.
# Only SERVICE_BUSY is retried; all other service errors fail immediately.
function RPC($request){
 $deadline=[DateTime]::UtcNow.AddSeconds(80)
 for(;;){
  try{return RPCOnce $request}catch{
   if($_.Exception.Message -notlike 'SERVICE_BUSY:*' -or [DateTime]::UtcNow -ge $deadline){throw}
   Write-Host "WAIT: $($request.action) for network operation"
   Start-Sleep -Seconds 1
  }
 }
}
function Assert-V6OnlyRecovery {
 $policy = & sc.exe qfailure V6Only | Out-String
 if($LASTEXITCODE -ne 0 -or $policy -notmatch '(?s)\b86400\b.*\b5000\b.*\b10000\b.*\b30000\b'){
  throw "Missing V6Only recovery delays or reset period: $policy"
 }
}
function Test-V6OnlyCrashRecovery {
 # Only run on the disposable VM above, before enabling forwarding.
 $before = Get-CimInstance Win32_Service -Filter "Name='V6Only'"
 $process = Get-Process -Id $before.ProcessId -ErrorAction Stop
 if($process.Path -ne (Join-Path $serviceRoot 'v6service.exe')){throw 'Unexpected service executable'}
 Stop-Process -InputObject $process -Force
 $deadline = [DateTime]::UtcNow.AddSeconds(45)
 do {
  Start-Sleep -Milliseconds 500
  $after = Get-CimInstance Win32_Service -Filter "Name='V6Only'"
  if($after.State -eq 'Running' -and $after.ProcessId -ne $before.ProcessId){
   RPC @{action='status'} | Out-Null
   return
  }
 } while([DateTime]::UtcNow -lt $deadline)
 throw 'SCM did not restart V6Only after unexpected termination'
}
try{
 Write-Host 'CHECK: install MSI'
 $p=Start-Process msiexec.exe -ArgumentList "/i `"$($msi.FullName)`" /qn /norestart /l*v `"$out/install.log`"" -Wait -PassThru
 if($p.ExitCode -notin @(0,3010)){throw "MSI install failed: $($p.ExitCode)"}
 $service=Get-Service V6Only;if($service.Status -ne 'Running'){throw 'Installed service is not running'}
 Write-Host 'CHECK: initial service status'
 $initial=RPC @{action='status'}
 $initial|ConvertTo-Json -Depth 12|Set-Content "$out/status.json"
 if($initial.flows -isnot [Array]){throw 'Empty flow list must serialize as a JSON array for the desktop UI'}
 $bad=$false;try{RPC @{action='arbitrary-shell';url='whoami'}}catch{$bad=$true};if(!$bad){throw 'RPC allowlist missing'}
 $installed=Join-Path $env:ProgramFiles 'V6Only'
 $serviceRoot=Join-Path $env:ProgramFiles 'V6Only Service'
 $runtime=Get-ItemPropertyValue 'HKLM:\Software\buaa\V6Only' 'RuntimeDirectory'
 if($runtime.TrimEnd('\') -ne (Join-Path $serviceRoot 'windows')){throw 'Unexpected runtime location'}
 if(Test-Path (Join-Path $installed 'v6service.exe')){throw 'Service still depends on desktop location'}
 Write-Host 'CHECK: MSI configures recovery and SCM restarts a crashed service'
 Assert-V6OnlyRecovery
 Test-V6OnlyCrashRecovery
 # Run the exact installer invoked by the desktop button, including recovery
 # from a disabled/stopped service and from a missing service registration.
 $installer=Join-Path $runtime 'desktop-install.ps1'
 if(!(Test-Path $installer)){throw 'Desktop service installer was not bundled'}
 Write-Host 'CHECK: desktop installer restores disabled service'
 Stop-Service V6Only
 Set-Service V6Only -StartupType Disabled
 & powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $installer
 if($LASTEXITCODE -ne 0 -or (Get-Service V6Only).Status -ne 'Running'){throw 'Desktop installer failed to start disabled service'}
 Assert-V6OnlyRecovery
 RPC @{action='status'}|Out-Null
 Write-Host 'CHECK: desktop installer recreates missing service'
 Stop-Service V6Only
 & sc.exe delete V6Only
 if($LASTEXITCODE -ne 0){throw 'Could not remove fixture service registration'}
 $service.Dispose()
 for($i=0;$i -lt 40;$i++){if(!(Get-Service V6Only -ErrorAction SilentlyContinue)){break};Start-Sleep -Milliseconds 250}
 & powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -File $installer
 if($LASTEXITCODE -ne 0 -or (Get-Service V6Only).Status -ne 'Running'){throw 'Desktop installer failed to recreate service'}
 Assert-V6OnlyRecovery
 RPC @{action='status'}|Out-Null
 $gui=Get-ChildItem $installed -Filter '*.exe'|Where-Object Name -ne 'v6service.exe'|Select-Object -First 1
 if(!$gui){throw 'Desktop executable missing'}
 $app=Start-Process $gui.FullName -PassThru;Start-Sleep 5;if($app.HasExited){throw 'Desktop GUI exited during launch'};Stop-Process $app.Id -Force
 # Exercise actual Wintun global capture. Hosted VM has no external IPv6;
 # successful connection to a literal IPv4 proves the v4-only path remains usable.
 Write-Host 'CHECK: strict default preserves an IPv4-only physical network'
 RPC @{action='enable'}|Out-Null
 $strict=RPC @{action='status'}
 if($strict.allow_ipv4_fallback){throw 'Fallback must default to disabled'}
 if(!($strict.ipv6_interface -match 'inet6 [23][0-9a-fA-F]{3}:') -and $strict.enabled){throw 'Strict mode took over an IPv4-only network'}
 Write-Host 'CHECK: explicitly opt in to IPv4 fallback for the hosted VM'
 RPC @{action='set_fallback';allow_fallback=$true}|Out-Null
 Write-Host 'CHECK: enable forwarding'
 RPC @{action='enable'}|ConvertTo-Json -Depth 12|Set-Content "$out/enabled.json"
 if(!(RPC @{action='status'}).enabled){throw 'Network controller did not enable'}
 & curl.exe --noproxy '*' -fsS --max-time 20 http://1.1.1.1/ -o NUL
 if($LASTEXITCODE){throw 'Physical IPv4 through Wintun failed'}
 Write-Host 'CHECK: desktop diagnostics run in the active forwarding core'
 $diagnosis=RPC @{action='diagnose';url='http://1.1.1.1/'}
 if($diagnosis.dns_scope -ne 'live' -or !$diagnosis.http_status -or !$diagnosis.flows){throw 'Running core did not answer the site probe'}
 $diagnosis|ConvertTo-Json -Depth 12|Set-Content "$out/live-diagnosis.json"

 Start-Sleep 2
 $active=RPC @{action='status'}
 $active|ConvertTo-Json -Depth 12|Set-Content "$out/active-status.json"
 if($active.flows -isnot [Array] -or $active.flows.Count -lt 1){throw 'Active flow list must serialize as a nonempty JSON array'}
 foreach($flow in $active.flows){
  if(!$flow.host -or !$flow.remote -or $flow.network -notin @('tcp4','tcp6','udp4','udp6')){throw 'Flow must be a real connection, not a nested PowerShell wrapper'}
  if($null -eq $flow.upload_bytes -or $null -eq $flow.download_bytes){throw 'Flow is missing traffic byte counters'}
 }
 if(!($active.flows|Where-Object {($_.upload_bytes -gt 0) -and ($_.download_bytes -gt 0)})){throw 'No flow contains actual upload and download bytes'}

 $stats=RPC @{action='stats';from=0;to=[DateTimeOffset]::UtcNow.ToUnixTimeSeconds()+1}
 if(($stats.v4_up+$stats.v4_down) -le 0){throw 'Traffic counters were not persisted'}
 $stats|ConvertTo-Json -Depth 12|Set-Content "$out/stats.json"
 Write-Host 'CHECK: incremental summary, DNS-only routing and profile switch'
 $summary=RPC @{action='summary'}
 if(($summary.v4_up+$summary.v4_down) -lt ($stats.v4_up+$stats.v4_down)){throw 'Summary fell behind persisted traffic'}
 RPC @{action='save_preferences';preferences=@{campus='dns';other='dns';budget_mib=500}}|Out-Null
 $light=RPC @{action='status'}
 if(!$light.enabled -or $light.health.policy -ne 'dns-only'){throw 'DNS-only did not start'}
 $tun=Get-NetAdapter -Name 'v6only-tun'
 if(@(Get-NetRoute -InterfaceIndex $tun.ifIndex|Where-Object DestinationPrefix -in @('0.0.0.0/1','128.0.0.0/1','::/1','8000::/1')).Count){throw 'DNS-only captured a broad route'}
 if((RPC @{action='preferences'}).budget_mib -ne 500){throw 'Preferences lost'}
 RPC @{action='save_preferences';preferences=@{}}|Out-Null
 if((RPC @{action='pulse'}).health.policy -ne 'ipv6-preferred-with-ipv4-fallback'){throw 'Fallback preference lost'}
 Write-Host 'CHECK: disable and persisted history'
 RPC @{action='disable'}|Out-Null
 $saved=$stats.v4_up+$stats.v4_down
 if(((RPC @{action='stats';from=0;to=[DateTimeOffset]::UtcNow.ToUnixTimeSeconds()+1}).v4_up) -lt $stats.v4_up){throw 'Stopped history disappeared'}
 # Uninstall while active to verify service-stop cleanup as well as service removal.
 RPC @{action='enable'}|Out-Null
}finally{
 Write-Host 'CHECK: uninstall and restore network'
 Copy-Item "$env:ProgramData/v6only/*.log" $out -ErrorAction SilentlyContinue
 $p=Start-Process msiexec.exe -ArgumentList "/x `"$($msi.FullName)`" /qn /norestart /l*v `"$out/uninstall.log`"" -Wait -PassThru
 if($p.ExitCode -notin @(0,3010)){throw "MSI uninstall failed: $($p.ExitCode)"}
}
New-Item -ItemType File "$out/watchdog.done" -Force|Out-Null
if(Test-Path "$out/watchdog-restored.flag"){throw 'Independent watchdog restored networking after test stalled'}
if(Get-Service V6Only -ErrorAction SilentlyContinue){throw 'Service left behind after uninstall'}
if(Test-Path (Join-Path $serviceRoot 'v6service.exe')){throw 'Service binary left behind after uninstall'}
if(Get-ItemPropertyValue 'HKLM:\Software\buaa\V6Only' 'RuntimeDirectory' -ErrorAction SilentlyContinue){throw 'Runtime registration left behind after uninstall'}
$after=@(Get-DnsClientServerAddress|Where-Object InterfaceIndex -in $baselineIndexes|Select-Object InterfaceIndex,AddressFamily,ServerAddresses)|ConvertTo-Json -Depth 5 -Compress
if($baseline -ne $after){throw 'DNS was not restored after uninstall'}
$owned=Get-NetAdapter -Name 'v6only-tun' -ErrorAction SilentlyContinue
if($owned -and @(Get-NetRoute -InterfaceIndex $owned.ifIndex -ErrorAction SilentlyContinue|Where-Object DestinationPrefix -in @('0.0.0.0/1','128.0.0.0/1','::/1','8000::/1')).Count){throw 'Owned routes left behind'}
Write-Host 'PASS: MSI installation, desktop service repair/recreation, service IPC, GUI launch, Wintun IPv4, persistent traffic, uninstall and DNS/routes recovery'
