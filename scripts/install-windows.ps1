<#
.SYNOPSIS
  Install gvx-actions-runner and rungvx as a Windows service.

.DESCRIPTION
  Creates the service gvx-actions-runner-<Name>, which runs as the virtual account
  NT SERVICE\gvx-actions-runner-<Name> and reads
  %ProgramData%\gvx-actions-runner\<Name>.env. gvx runs linux/amd64 (or linux/arm64)
  jobs on the Windows Hypervisor Platform (whpx).

  Run from an elevated PowerShell:

    irm https://raw.githubusercontent.com/gosuda/gvx-serverless-actions-runner/main/scripts/install-windows.ps1 -OutFile install-windows.ps1
    .\install-windows.ps1 -Name gvx-win

  Then edit the env file and run: Start-Service gvx-actions-runner-gvx-win

.PARAMETER Name
  Instance name; also the default scale set name in a new env file.
.PARAMETER Version
  Release of gvx-actions-runner (default: latest).
.PARAMETER Binary
  Install a local gvx-actions-runner.exe instead of a release.
.PARAMETER EnableHypervisorPlatform
  Enable the HypervisorPlatform feature when it is off. Windows needs a restart afterwards.
.PARAMETER Uninstall
  Stop and delete the service. Add -Purge to also delete its env file, logs, and cache.
#>
[CmdletBinding()]
param(
  [Parameter(Mandatory = $true)][ValidatePattern('^[A-Za-z0-9][A-Za-z0-9_.-]*$')][string]$Name,
  [string]$Version = 'latest',
  [string]$RungvxVersion = '',
  [string]$Binary = '',
  [string]$InstallDir = (Join-Path $env:ProgramFiles 'gvx-actions-runner'),
  [string]$DataDir = (Join-Path $env:ProgramData 'gvx-actions-runner'),
  [switch]$EnableHypervisorPlatform,
  [switch]$Uninstall,
  [switch]$Purge
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12

$Repo = 'gosuda/gvx-serverless-actions-runner'
$Service = "gvx-actions-runner-$Name"
$Account = "NT SERVICE\$Service"
$EnvFile = Join-Path $DataDir "$Name.env"
$LogDir = Join-Path $DataDir 'logs'
$CacheDir = Join-Path $DataDir 'cache'

$principal = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  throw 'Run this script from an elevated PowerShell.'
}

function Invoke-Sc([string[]]$ScArgs) {
  $out = & sc.exe @ScArgs 2>&1
  if ($LASTEXITCODE -ne 0) { throw "sc.exe $($ScArgs -join ' ') failed: $out" }
}

if ($Uninstall) {
  if (Get-Service -Name $Service -ErrorAction SilentlyContinue) {
    Stop-Service -Name $Service -Force -ErrorAction SilentlyContinue
    (Get-Service -Name $Service).WaitForStatus('Stopped', [TimeSpan]::FromSeconds(120))
    Invoke-Sc @('delete', $Service)
  }
  if ($Purge) {
    Remove-Item -Force -ErrorAction SilentlyContinue $EnvFile, (Join-Path $LogDir "$Name.log")
    Remove-Item -Recurse -Force -ErrorAction SilentlyContinue (Join-Path $CacheDir $Name)
  }
  Write-Host "Removed $Service. Binaries in $InstallDir were kept."
  return
}

switch ($env:PROCESSOR_ARCHITECTURE) {
  'AMD64' { $Arch = 'amd64' }
  'ARM64' { $Arch = 'arm64' }
  default { throw "Unsupported architecture: $env:PROCESSOR_ARCHITECTURE" }
}

$whp = (Get-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform).State
if ($whp -ne 'Enabled') {
  if ($EnableHypervisorPlatform) {
    Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All -NoRestart | Out-Null
    Write-Warning 'Enabled HypervisorPlatform. Restart Windows before you start the service.'
  } else {
    Write-Warning "HypervisorPlatform is $whp. gvx needs it: rerun with -EnableHypervisorPlatform, or run Enable-WindowsOptionalFeature -Online -FeatureName HypervisorPlatform -All, then restart Windows."
  }
}

$Tmp = Join-Path ([IO.Path]::GetTempPath()) ("gvx-install-" + [Guid]::NewGuid())
New-Item -ItemType Directory -Path $Tmp | Out-Null

function Get-Verified([string]$BaseUrl, [string]$Asset) {
  $file = Join-Path $Tmp $Asset
  Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Asset" -OutFile $file
  $sums = (Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/SHA256SUMS").Content
  if ($sums -is [byte[]]) { $sums = [Text.Encoding]::UTF8.GetString($sums) }
  $line = ($sums -split "`n") | Where-Object { $_ -match ("\s\*?" + [Regex]::Escape($Asset) + '\s*$') } | Select-Object -First 1
  if (-not $line) { throw "No checksum for $Asset" }
  $want = ($line.Trim() -split '\s+')[0].ToLowerInvariant()
  $got = (Get-FileHash -Algorithm SHA256 -Path $file).Hash.ToLowerInvariant()
  if ($want -ne $got) { throw "Checksum mismatch for $Asset" }
  Write-Host "${Asset}: OK"
  return $file
}

try {
  if ($Version -eq 'latest' -and -not $Binary) {
    $Version = (Invoke-RestMethod -UseBasicParsing "https://api.github.com/repos/$Repo/releases/latest").tag_name
  }
  $Ref = if ($Binary) { 'main' } else { $Version }
  if (-not $RungvxVersion) {
    $RungvxVersion = (Invoke-WebRequest -UseBasicParsing "https://raw.githubusercontent.com/$Repo/$Ref/RUNGVX_VERSION").Content
    if ($RungvxVersion -is [byte[]]) { $RungvxVersion = [Text.Encoding]::UTF8.GetString($RungvxVersion) }
    $RungvxVersion = $RungvxVersion.Trim()
  }

  New-Item -ItemType Directory -Force -Path $InstallDir, $DataDir, $LogDir, $CacheDir | Out-Null
  $existing = Get-Service -Name $Service -ErrorAction SilentlyContinue
  if ($existing -and $existing.Status -ne 'Stopped') {
    Stop-Service -Name $Service -Force
    $existing.WaitForStatus('Stopped', [TimeSpan]::FromSeconds(120))
  }

  Write-Host "Installing rungvx $RungvxVersion"
  $zip = Get-Verified "https://github.com/gfire-sigs/gvx/releases/download/$RungvxVersion" "rungvx-$RungvxVersion-windows-$Arch.zip"
  Expand-Archive -Force -Path $zip -DestinationPath (Join-Path $Tmp 'rungvx')
  $exe = Get-ChildItem -Recurse -Filter rungvx.exe (Join-Path $Tmp 'rungvx') | Select-Object -First 1
  Copy-Item -Force $exe.FullName (Join-Path $InstallDir 'rungvx.exe')

  if ($Binary) {
    Write-Host "Installing gvx-actions-runner from $Binary"
    Copy-Item -Force $Binary (Join-Path $InstallDir 'gvx-actions-runner.exe')
  } else {
    Write-Host "Installing gvx-actions-runner $Version"
    $zip = Get-Verified "https://github.com/$Repo/releases/download/$Version" "gvx-actions-runner-$Version-windows-$Arch.zip"
    Expand-Archive -Force -Path $zip -DestinationPath (Join-Path $Tmp 'runner')
    Copy-Item -Force (Join-Path $Tmp 'runner\gvx-actions-runner.exe') (Join-Path $InstallDir 'gvx-actions-runner.exe')
  }
  Get-ChildItem $InstallDir -Filter *.exe | Unblock-File

  $newEnv = -not (Test-Path $EnvFile)
  if ($newEnv) {
    @(
      '# Every flag has a GVX_RUNNER_<FLAG> variable; run gvx-actions-runner.exe -h for the list.',
      'GVX_RUNNER_URL=https://github.com/OWNER/REPO',
      "GVX_RUNNER_NAME=$Name",
      'GVX_RUNNER_TOKEN=',
      'GVX_RUNNER_MIN_RUNNERS=0',
      'GVX_RUNNER_MAX_RUNNERS=2',
      'GVX_RUNNER_RUNNER_MEMORY=4g',
      'GVX_RUNNER_RUNNER_CPUS=2',
      'GVX_RUNNER_WORK_DISK_SIZE=20g',
      "GVX_RUNNER_CACHE_DIR=$(Join-Path $CacheDir $Name)",
      "GVX_RUNNER_RUNGVX=$(Join-Path $InstallDir 'rungvx.exe')",
      'GVX_RUNNER_HEALTH_ADDR=127.0.0.1:9469'
    ) | Set-Content -Encoding Ascii -Path $EnvFile
  }

  $bin = '"{0}" --env-file "{1}" --log-file "{2}"' -f (Join-Path $InstallDir 'gvx-actions-runner.exe'), $EnvFile, (Join-Path $LogDir "$Name.log")
  if (-not $existing) {
    New-Service -Name $Service -BinaryPathName $bin -DisplayName "gvx GitHub Actions runner ($Name)" `
      -Description 'Scale-to-zero GitHub Actions runners in gvx sandboxes' -StartupType Automatic | Out-Null
  } else {
    Invoke-Sc @('config', $Service, 'binPath=', $bin)
  }
  # A per-service virtual account: no password, no rights beyond the ACLs below.
  Invoke-Sc @('config', $Service, 'obj=', $Account, 'start=', 'delayed-auto')
  Invoke-Sc @('sidtype', $Service, 'unrestricted')
  Invoke-Sc @('failure', $Service, 'reset=', '86400', 'actions=', 'restart/5000/restart/10000/restart/30000')
  Invoke-Sc @('failureflag', $Service, '1')

  New-Item -ItemType Directory -Force -Path (Join-Path $CacheDir $Name) | Out-Null
  & icacls.exe $EnvFile /inheritance:r /grant:r '*S-1-5-32-544:F' '*S-1-5-18:F' "${Account}:R" | Out-Null
  & icacls.exe (Join-Path $CacheDir $Name) /grant "${Account}:(OI)(CI)M" | Out-Null
  & icacls.exe $LogDir /grant "${Account}:(OI)(CI)M" | Out-Null

  & (Join-Path $InstallDir 'rungvx.exe') version | Select-Object -First 1
  & (Join-Path $InstallDir 'gvx-actions-runner.exe') version

  if ($newEnv) {
    Write-Host ""
    Write-Host "Wrote $EnvFile. Set GVX_RUNNER_URL and credentials, then run: Start-Service $Service"
  } else {
    Start-Service -Name $Service
    Write-Host "Started $Service."
  }
  Write-Host "Logs:   Get-Content -Wait $(Join-Path $LogDir "$Name.log")"
  Write-Host "Remove: .\install-windows.ps1 -Name $Name -Uninstall [-Purge]"
} finally {
  Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $Tmp
}
