<#
.SYNOPSIS
  Install hub.exe or agent.exe as an auto-starting, self-healing Task Scheduler task.

.EXAMPLE
  # Server PC (admin PowerShell): hub and the server's own agent, at boot, as SYSTEM
  .\install-task.ps1 -Role hub
  .\install-task.ps1 -Role agent -Config C:\homelab\agent-server.json

.EXAMPLE
  # Main PC (admin PowerShell): the agent at log on, as you, with highest privileges
  .\install-task.ps1 -Role agent -When logon

.NOTES
  Task Scheduler's own "restart on failure" never fires when a program that started fine later exits with
  an error. It only covers failures to launch (tested). So the task also has a watchdog trigger every minute
  with MultipleInstances=IgnoreNew: it does nothing while the program runs, and relaunches it within a
  minute after it dies.
  Uninstall: Unregister-ScheduledTask "Homelab hub" -Confirm:$false; Stop-Process -Name hub
#>
param(
  [Parameter(Mandatory)][ValidateSet('hub', 'agent')][string]$Role,
  [ValidateSet('startup', 'logon')][string]$When = 'startup',
  [string]$Dir = 'C:\homelab',
  [string]$Config,          # default: <Dir>\<Role>.json
  [switch]$Limited          # logon only: run without elevation (no admin needed; can't kill elevated processes)
)
$ErrorActionPreference = 'Stop'
$exe = Join-Path $Dir "$Role.exe"
if (-not $Config) { $Config = Join-Path $Dir "$Role.json" }
$log = Join-Path $Dir "$Role.log"
foreach ($f in $exe, $Config) { if (-not (Test-Path $f)) { throw "missing $f" } }
$isAdmin = ([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
if (($When -eq 'startup' -or -not $Limited) -and -not $isAdmin) { throw 'run this from an admin PowerShell (or use -When logon -Limited)' }

$name = "Homelab $Role"
$me = "$env:USERDOMAIN\$env:USERNAME"
$action = New-ScheduledTaskAction -Execute $exe -Argument "-config `"$Config`" -log `"$log`"" -WorkingDirectory $Dir
$watchdog = New-ScheduledTaskTrigger -Once -At (Get-Date) -RepetitionInterval (New-TimeSpan -Minutes 1)  # repeats indefinitely
if ($When -eq 'startup') {
  $start = New-ScheduledTaskTrigger -AtStartup
  $principal = New-ScheduledTaskPrincipal -UserId 'SYSTEM' -LogonType ServiceAccount -RunLevel Highest
} else {
  # As you, in your desktop session, so apps that detached scripts relaunch appear on your screen.
  $start = New-ScheduledTaskTrigger -AtLogOn -User $me
  $level = if ($Limited) { 'Limited' } else { 'Highest' }
  $principal = New-ScheduledTaskPrincipal -UserId $me -LogonType Interactive -RunLevel $level
}
$settings = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -ExecutionTimeLimit ([TimeSpan]::Zero) `
  -StartWhenAvailable -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -DontStopOnIdleEnd   # ExecutionTimeLimit 0: the default 72h would kill it
Register-ScheduledTask -TaskName $name -Action $action -Trigger $start, $watchdog -Principal $principal -Settings $settings -Force | Out-Null

# A copy started by hand would hold the port (hub) or fight over the token (agent): hand over to the task.
Get-Process $Role -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe } | Stop-Process -Force
Start-ScheduledTask $name
Start-Sleep 3
$p = Get-Process $Role -ErrorAction SilentlyContinue | Where-Object { $_.Path -eq $exe }
"$name : task $((Get-ScheduledTask $name).State), process $(if ($p) { "running (pid $($p.Id))" } else { 'NOT running' })"
"log: $log"
Get-Content $log -Tail 5 -ErrorAction SilentlyContinue
