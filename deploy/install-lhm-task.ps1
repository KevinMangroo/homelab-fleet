<#
.SYNOPSIS
  Run LibreHardwareMonitor (LHM) at boot as SYSTEM, so agents can read Windows CPU temperatures from
  http://127.0.0.1:8085/data.json, with nobody logged in, and self-healing like the hub/agent tasks.

  Before running this, once, by hand: start LibreHardwareMonitor.exe as admin, turn on
  Options → Remote Web Server → Run (port 8085), then File → Exit. That saves the setting to
  LibreHardwareMonitor.config next to the exe.

.EXAMPLE
  .\install-lhm-task.ps1 -Exe C:\homelab\lhm\LibreHardwareMonitor.exe     # admin PowerShell
#>
param([string]$Exe = 'C:\homelab\lhm\LibreHardwareMonitor.exe')
$ErrorActionPreference = 'Stop'
if (-not (Test-Path $Exe)) { throw "missing $Exe" }
$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (-not $isAdmin) { throw 'run this from an admin PowerShell' }

# LHM's web server listens on every interface. Block it from the network; the agent reads it over loopback,
# which Windows Firewall doesn't filter. A block rule beats any allow rule LHM's first-run prompt created.
$rule = 'Homelab: block LibreHardwareMonitor web from network'
if (-not (Get-NetFirewallRule -DisplayName $rule -ErrorAction SilentlyContinue)) {
  New-NetFirewallRule -DisplayName $rule -Direction Inbound -Program $Exe -Action Block -Profile Any | Out-Null
}

$name = 'Homelab LHM'
$action = New-ScheduledTaskAction -Execute $Exe -WorkingDirectory (Split-Path $Exe)
$watchdog = New-ScheduledTaskTrigger -Once -At (Get-Date) -RepetitionInterval (New-TimeSpan -Minutes 1)
$principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) `
  -StartWhenAvailable -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -DontStopOnIdleEnd
Register-ScheduledTask -TaskName $name -Action $action -Trigger (New-ScheduledTaskTrigger -AtStartup), $watchdog `
  -Principal $principal -Settings $settings -Force | Out-Null
Get-Process LibreHardwareMonitor -ErrorAction SilentlyContinue | Stop-Process -Force   # hand over to the task
Start-ScheduledTask $name

for ($i = 0; $i -lt 15; $i++) {
  Start-Sleep 2
  try {
    $json = (Invoke-WebRequest -UseBasicParsing -TimeoutSec 2 http://127.0.0.1:8085/data.json).Content
    $pkg = [regex]::Match($json, '"Text"\s*:\s*"(CPU Package|Core \(Tctl/Tdie\))"[^}]*?"Value"\s*:\s*"([^"]+)"')
    "LHM web server is up. CPU package: $(if ($pkg.Success) { $pkg.Groups[2].Value } else { 'not found (the agent falls back to the hottest core)' })"
    return
  } catch {}
}
'LHM started but http://127.0.0.1:8085/data.json is not answering: is Remote Web Server enabled in its config?'
