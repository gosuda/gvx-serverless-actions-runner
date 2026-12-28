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

function Get-Verified([string]$BaseUrl, [string]$Asset) {
  $file = Join-Path $Tmp $Asset
  Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/$Asset" -OutFile $file
  $sums = (Invoke-WebRequest -UseBasicParsing -Uri "$BaseUrl/SHA256SUMS").Content
  if ($sums -is [byte[]]) { $sums = [Text.Encoding]::UTF8.GetString($sums) }
  $pattern = '^[0-9a-fA-F]{64}\s+\*?' + [Regex]::Escape($Asset) + '\s*$'
  $lines = @(($sums -split "`n") | Where-Object { $_ -cmatch $pattern })
  if ($lines.Count -ne 1) { throw "Expected one checksum for $Asset" }
  $want = $lines[0].Substring(0, 64).ToLowerInvariant()
  $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $file).Hash.ToLowerInvariant()
  if ($want -ne $got) { throw "Checksum mismatch for $Asset" }
  Write-Host "${Asset}: OK"
  return $file
}

function Expand-Binary([string]$Zip, [string]$Member, [string]$Destination) {
  # Never let the archive choose where to write. Reject ambiguous layouts
  # and extract only the single executable at the release's expected path.
  $archive = [IO.Compression.ZipFile]::OpenRead($Zip)
  try {
    $binaryEntry = $null
    foreach ($entry in $archive.Entries) {
      $path = $entry.FullName.Replace('\', '/')
      if ($path -match '^/|:|(^|/)\.\.(/|$)') { throw "Invalid ZIP path: $path" }
      if ($path -eq $Member) {
        if ($binaryEntry) { throw "Duplicate ZIP entry: $Member" }
        $binaryEntry = $entry
      }
    }
    if (-not $binaryEntry -or -not $binaryEntry.Length) { throw "Missing or empty ZIP entry: $Member" }
    [IO.Compression.ZipFileExtensions]::ExtractToFile($binaryEntry, $Destination)
  } finally { $archive.Dispose() }
}

function Stop-Runner {
  $current = Get-Service -Name $Service
  if ($current.Status -ne 'Stopped') {
    Stop-Service -Name $Service -Force
    $current.WaitForStatus('Stopped', [TimeSpan]::FromSeconds(120))
  }
}

function Start-Runner {
  Start-Service -Name $Service
  (Get-Service -Name $Service).WaitForStatus('Running', [TimeSpan]::FromSeconds(120))
}

function Set-ServicePath([string]$Path) {
  $result = Invoke-CimMethod -InputObject $serviceConfig -MethodName Change -Arguments @{ PathName = $Path }
  if ($result.ReturnValue -ne 0) { throw "Cannot set $Service command line (code $($result.ReturnValue))" }
}

function Invoke-Acl([string[]]$AclArgs) {
  # Even a failed icacls call can partially apply its changes.
  $aclTargets.Add($AclArgs[0])
  & icacls.exe @AclArgs | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "Cannot set permissions on $($AclArgs[0])" }
}

# All instances can share binaries and log permissions. Hold the named handle
# through rollback. Checking creation also rejects same-thread reentry, which
# waiting on a mutex would allow.
$Tmp = $null
$keepBackup = $false
$createdLock = $false
$installLock = [Threading.Mutex]::new($false, 'Global\gvx-actions-runner-installer', [ref]$createdLock)
try {
  if (-not $createdLock) { throw 'Another gvx-actions-runner installation is in progress. Retry when it finishes.' }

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

  Add-Type -AssemblyName System.IO.Compression.FileSystem
  $stage = Join-Path ([IO.Path]::GetTempPath()) ("gvx-install-" + [Guid]::NewGuid())
  $Tmp = (New-Item -ItemType Directory -Path $stage).FullName
  if ($Version -eq 'latest' -and -not $Binary) {
    $Version = (Invoke-RestMethod -UseBasicParsing "https://api.github.com/repos/$Repo/releases/latest").tag_name
  }
  $Ref = if ($Binary) { 'main' } else { $Version }
  if (-not $RungvxVersion) {
    $content = (Invoke-WebRequest -UseBasicParsing "https://raw.githubusercontent.com/$Repo/$Ref/RUNGVX_VERSION").Content
    if ($content -is [byte[]]) { $content = [Text.Encoding]::UTF8.GetString($content) }
    $RungvxVersion = $content.Trim()
  }
  if ($Ref -notmatch '^[a-z0-9._+-]+$' -or $RungvxVersion -notmatch '^[a-z0-9._+-]+$') {
    throw 'Invalid release tag'
  }

  $asset = "rungvx-$RungvxVersion-windows-$Arch"
  $zip = Get-Verified "https://github.com/gfire-sigs/gvx/releases/download/$RungvxVersion" "$asset.zip"
  Expand-Binary $zip "$asset/rungvx.exe" (Join-Path $Tmp 'rungvx.exe')
  $runner = Join-Path $Tmp 'gvx-actions-runner.exe'
  if ($Binary) {
    if (-not (Test-Path -LiteralPath $Binary -PathType Leaf)) { throw "Invalid binary: $Binary" }
    Copy-Item -LiteralPath $Binary -Destination $runner
  } else {
    $zip = Get-Verified "https://github.com/$Repo/releases/download/$Version" "gvx-actions-runner-$Version-windows-$Arch.zip"
    Expand-Binary $zip 'gvx-actions-runner.exe' $runner
  }
  $files = 'rungvx.exe', 'gvx-actions-runner.exe'
  foreach ($file in $files) {
    $exe = Join-Path $Tmp $file
    Unblock-File -LiteralPath $exe
    $output = & $exe version
    if ($LASTEXITCODE -ne 0) { throw "Version check failed for $file" }
    $output | Select-Object -First 1
  }

  # Observe the service before taking snapshots that a competing install could change.
  $displayName = "gvx GitHub Actions runner ($Name)"
  $existing = Get-Service -Name $Service -ErrorAction SilentlyContinue
  if ($existing) {
    if ($existing.DisplayName -match ('^' + [Regex]::Escape($displayName) + ' \[[0-9a-f-]{36}\]$')) {
      throw "Another installation in progress for $Service"
    }
    if ($existing.Status -notin 'Running', 'Stopped') { throw "Cannot update while $Service is $($existing.Status)" }
    $serviceConfig = Get-CimInstance -ClassName Win32_Service -Filter "Name='$Service'"
    $oldBin = $serviceConfig.PathName
    if (-not $oldBin) { throw "Cannot read the command line for $Service" }
  }
  $wasRunning = $existing -and $existing.Status -eq 'Running'

  $newEnv = -not (Test-Path -LiteralPath $EnvFile)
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
    ) | Set-Content -Encoding Ascii -LiteralPath (Join-Path $Tmp 'example.env')
  }

  $bin = '"{0}" --env-file "{1}" --log-file "{2}"' -f (Join-Path $InstallDir 'gvx-actions-runner.exe'), $EnvFile, (Join-Path $LogDir "$Name.log")
  $instanceCache = Join-Path $CacheDir $Name
  New-Item -ItemType Directory -Force -Path $InstallDir, $DataDir, $LogDir, $instanceCache | Out-Null
  foreach ($file in $files) {
    $dest = Join-Path $InstallDir $file
    if (Test-Path -LiteralPath $dest) {
      if (-not (Test-Path -LiteralPath $dest -PathType Leaf)) { throw "Not a file: $dest" }
      Copy-Item -LiteralPath $dest -Destination (Join-Path $Tmp "$file.old")
    }
  }

  $configureAccess = -not $existing -or $newEnv -or $bin -cne $oldBin
  $oldAcls = @{}
  $aclTargets = [Collections.Generic.List[string]]::new()
  if ($configureAccess) {
    foreach ($target in $EnvFile, $instanceCache, $LogDir) {
      if (Test-Path -LiteralPath $target) { $oldAcls[$target] = Get-Acl -LiteralPath $target }
    }
  }
  $changed = @()
  $creationMarker = $null
  $created = $createdEnv = $pathChanged = $starting = $false
  try {
    if (-not $existing) {
      # Reserve the name before touching shared files. A competing installer
      # can use the same binaries or env even when its other paths differ.
      # The marker identifies our registration if New-Service itself throws.
      $creationMarker = "$displayName [$([Guid]::NewGuid())]"
      New-Service -Name $Service -BinaryPathName $bin -DisplayName $creationMarker `
        -Description 'Scale-to-zero GitHub Actions runners in gvx sandboxes' -StartupType Disabled | Out-Null
      $created = $true
    }
    if ($wasRunning) { Stop-Runner }
    foreach ($file in $files) {
      # Include the current file even when a failed copy leaves it truncated.
      $changed += $file
      Copy-Item -Force -LiteralPath (Join-Path $Tmp $file) -Destination (Join-Path $InstallDir $file)
    }
    if ($newEnv) {
      $createdEnv = $true
      Copy-Item -LiteralPath (Join-Path $Tmp 'example.env') -Destination $EnvFile
    }

    if ($created) {
      # A per-service virtual account: no password, no rights beyond the ACLs below.
      Invoke-Sc @('config', $Service, 'obj=', $Account, 'start=', 'delayed-auto')
      Invoke-Sc @('sidtype', $Service, 'unrestricted')
      Invoke-Sc @('failure', $Service, 'reset=', '86400', 'actions=', 'restart/5000/restart/10000/restart/30000')
      Invoke-Sc @('failureflag', $Service, '1')
    } elseif ($bin -cne $oldBin) {
      # Keep the existing account, startup and recovery policy intact.
      $pathChanged = $true
      Set-ServicePath $bin
    }
    if ($configureAccess) {
      Invoke-Acl @($EnvFile, '/inheritance:r', '/grant:r', '*S-1-5-32-544:F', '*S-1-5-18:F', "${Account}:R")
      Invoke-Acl @($instanceCache, '/grant', "${Account}:(OI)(CI)M")
      Invoke-Acl @($LogDir, '/grant', "${Account}:(OI)(CI)M")
    }
    if ($wasRunning -or ($created -and -not $newEnv)) {
      $starting = $true
      Start-Runner
    }
    if ($created) { Set-Service -Name $Service -DisplayName $displayName }
  } catch {
    $failure = $_
    $problems = [Collections.Generic.List[string]]::new()
    function Restore([scriptblock]$Step) {
      try { & $Step } catch { $problems.Add($_.Exception.Message) }
    }
    if ($starting) {
      Restore {
        if (-not $created -or (Get-Service -Name $Service).DisplayName -ceq $creationMarker) { Stop-Runner }
      }
    }
    if ($pathChanged) { Restore { Set-ServicePath $oldBin } }
    foreach ($file in $changed) {
      Restore {
        $backup = Join-Path $Tmp "$file.old"
        $dest = Join-Path $InstallDir $file
        if (Test-Path -LiteralPath $backup) {
          Copy-Item -Force -LiteralPath $backup -Destination $dest
        } elseif (Test-Path -LiteralPath $dest) {
          Remove-Item -LiteralPath $dest -Force
        }
      }
    }
    foreach ($target in $aclTargets) {
      if ($oldAcls.ContainsKey($target)) {
        Restore { Set-Acl -LiteralPath $target -AclObject $oldAcls[$target] }
      }
    }
    if ($createdEnv) { Restore { Remove-Item -LiteralPath $EnvFile -Force } }
    # Keep our reservation until all file and permission changes have been undone.
    if ($creationMarker) {
      Restore {
        $registered = Get-Service -Name $Service -ErrorAction SilentlyContinue
        if ($registered -and $registered.DisplayName -ceq $creationMarker) {
          Invoke-Sc @('delete', $Service)
        }
      }
    }
    if ($wasRunning -and -not $problems.Count) {
      Restore { if ((Get-Service -Name $Service).Status -ne 'Running') { Start-Runner } }
    }
    if ($problems.Count) {
      $keepBackup = $true
      Write-Warning "Rollback incomplete. Perform manual recovery before starting $Service. Check backups in $Tmp. $($problems -join ' ')"
    }
    throw $failure
  }

  if ($newEnv) {
    Write-Host "Wrote $EnvFile. Set GVX_RUNNER_URL and credentials, then run: Start-Service $Service"
  } elseif ($starting) {
    Write-Host "Started $Service."
  }
  Write-Host "Logs:   Get-Content -Wait $(Join-Path $LogDir "$Name.log")"
  Write-Host "Remove: .\install-windows.ps1 -Name $Name -Uninstall [-Purge]"
} finally {
  $installLock.Dispose()
  if ($Tmp -and -not $keepBackup) { Remove-Item -LiteralPath $Tmp -Recurse -Force -ErrorAction SilentlyContinue }
}
