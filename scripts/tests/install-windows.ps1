# Exercise the standalone installer with real ZIP files, isolated paths and a fake SCM.
param([guid]$ProbeId = [guid]::Empty)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$source = Get-Content -Raw -LiteralPath (Join-Path $PSScriptRoot '../install-windows.ps1')
# Use a unique host lock for this test and its child process.
$testId = if ($ProbeId -eq [guid]::Empty) { [guid]::NewGuid() } else { $ProbeId }
$testFile = $PSCommandPath
$source = $source.Replace('Global\gvx-actions-runner-installer', "Global\gvx-installer-test-$testId")
# Keep even a retained rollback backup inside this case's temporary root.
$source = $source.Replace('[IO.Path]::GetTempPath()', '$root')
# Bypass elevation and avoid launching a fixture .exe.
$source = $source -replace '(?s)\$principal = .*?\n}', ''
$source = $source -replace '& (\(Join-Path [^)]*\)|\$\w+) version', 'Test-Version $1'
$installer = [scriptblock]::Create($source)

function Assert($condition, $message) {
  if (-not $condition) { throw "$case - $message. Events: $($mock.events -join ', ')" }
}

function Get-WindowsOptionalFeature { $mock.queried = $true; @{ State = 'Enabled' } }
function Unblock-File { process {} }
function Test-Version($path) {
  $mock.events += "version $(Split-Path -Leaf $path)"
  Assert ((Get-Content -Raw -LiteralPath $path) -in 'new', 'local') 'Unexpected binary'
  $global:LASTEXITCODE = 0
}
function sc.exe {
  $mock.events += "sc $($args[0])"
  if ($args[0] -eq 'config') { $mock.startType = $args[-1] }
  if ($fault -eq 'sc' -and $args[0] -eq 'sidtype') {
    $mock.injected = $true
    $global:LASTEXITCODE = 1
    return
  }
  if ($args[0] -eq 'delete') {
    if ($fault -eq 'overlap' -and $sharing -eq 'both') {
      # Deleting the failed registration is the final rollback step.
      & (Get-Process -Id $PID).Path -NoProfile -NonInteractive -File $testFile -ProbeId $testId
      $mock.probe = $LASTEXITCODE
    }
    $mock.status = 'Absent'
  }
  $global:LASTEXITCODE = 0
}
function Get-Acl($LiteralPath) {
  return [pscustomobject]@{ Access = $mock.acls[$LiteralPath] }
}
function Set-Acl($LiteralPath, $AclObject) {
  $mock.acls[$LiteralPath] = $AclObject.Access
}
function icacls.exe {
  $mock.events += 'acl'
  $mock.acls[$args[0]] = $args[1..($args.Count - 1)] -join '|'
  if ($fault -eq 'cache-acl' -and (Split-Path -Leaf $args[0]) -eq 'demo') {
    $mock.injected = $true
    $global:LASTEXITCODE = 1
    return
  }
  $global:LASTEXITCODE = 0
}
function Get-Service {
  $mock.queried = $true
  if ($mock.status -eq 'Absent') { return }
  $svc = [pscustomobject]@{ Status = $mock.status; DisplayName = $mock.display }
  $svc | Add-Member ScriptMethod WaitForStatus {
    param($expected, $timeout)
    Assert ($mock.status -eq $expected) "Expected $expected"
  }
  return $svc
}
function New-Service($Name, $BinaryPathName, $DisplayName, $StartupType) {
  if ($fault -eq 'overlap') {
    # Re-enter on this thread after snapshots, before the first registration.
    & {
      $mock = $second
      $fault = 'contender'
      try { & $installer @other *> $null } catch { $mock.failure = $_.Exception.Message }
    }
  }
  $mock.events += 'create'
  Assert ($StartupType -eq 'Disabled') 'Started registration before disabling the service'
  $mock.startType = $StartupType
  $mock.path = $BinaryPathName
  $mock.status = 'Stopped'
  $mock.display = $DisplayName
  if ($fault -in 'partial', 'concurrent', 'shared-bin', 'shared-env') {
    $mock.injected = $true
    if ($fault -ne 'partial') {
      # Another installer wins the name immediately before our registration.
      $otherBin = if ($fault -eq 'shared-bin') { $install } else { Join-Path $root 'Other bin' }
      $otherData = if ($fault -eq 'shared-env') { $data } else { Join-Path $root 'Other data' }
      New-Item -ItemType Directory -Force -Path $otherBin, $otherData | Out-Null
      $mock.otherFiles = @(
        (Join-Path $otherBin 'rungvx.exe'), (Join-Path $otherBin 'gvx-actions-runner.exe'),
        (Join-Path $otherData 'demo.env')
      )
      foreach ($file in $mock.otherFiles) { [IO.File]::WriteAllText($file, "other $file") }
      $mock.path = '"{0}" --env-file "{1}"' -f $mock.otherFiles[1], $mock.otherFiles[2]
      $mock.display = 'gvx GitHub Actions runner (demo)'
      if ($fault -eq 'concurrent') { $mock.status = 'Running' }
    }
    throw 'Service creation failed after registration'
  }
}
function Set-Service($Name, $DisplayName) {
  if ($fault -eq 'overlap') { throw 'Display name failed' }
  $mock.display = $DisplayName
}
function Stop-Service {
  $mock.events += 'stop'
  $mock.status = 'Stopped'
}
function Start-Service {
  $mock.events += 'start'
  $mock.status = 'Running'
  if ($fault -eq 'restart' -and -not $mock.injected) {
    $mock.injected = $true
    throw 'Restart failed after starting'
  }
}
function Get-CimInstance { [pscustomobject]@{ PathName = $mock.path } }
function Invoke-CimMethod($InputObject, $MethodName, $Arguments) {
  $mock.events += 'configure'
  $mock.path = $Arguments.PathName
  if ($fault -eq 'config' -and -not $mock.injected) {
    $mock.injected = $true
    return @{ ReturnValue = 1 }
  }
  return @{ ReturnValue = 0 }
}

function Copy-Item {
  param([Alias('LiteralPath')]$Path, $Destination, [switch]$Force)
  if ($fault -eq 'rollback-file' -and $mock.injected -and $Destination -eq $live[0]) {
    throw 'Cannot restore rungvx'
  }
  Microsoft.PowerShell.Management\Copy-Item -LiteralPath $Path -Destination $Destination -Force:$Force
  if ($Destination -in $live) {
    $mock.events += "write $(Split-Path -Leaf $Destination)"
    if ($fault -in 'replace', 'rollback-file' -and $Destination -eq $live[1] -and -not $mock.injected) {
      $mock.injected = $true
      throw 'Copy failed after writing'
    }
  }
}

function Invoke-RestMethod { return @{ tag_name = 'v2' } }
function Invoke-WebRequest([string]$Uri, $OutFile, [switch]$UseBasicParsing) {
  $asset = ($Uri -split '/')[-1]
  $mock.events += "fetch $asset"
  if ($asset -eq 'SHA256SUMS') { return @{ Content = $mock.sums } }
  if ($asset -eq 'RUNGVX_VERSION') { return @{ Content = [Text.Encoding]::UTF8.GetBytes("v1`n") } }
  $runner = $asset -like 'gvx-actions-runner-*'
  if ($runner -and $fault -eq 'download') { throw 'Download failed' }
  $member = if ($runner) { 'gvx-actions-runner.exe' } else { "$($asset -replace '\.zip$','')/rungvx.exe" }
  if ($fault -eq 'layout' -and -not $runner) { $member = 'wrong-path/rungvx.exe' }
  $zip = [IO.Compression.ZipFile]::Open($OutFile, 'Create')
  try {
    $stream = $zip.CreateEntry($member).Open()
    try { $stream.Write([Text.Encoding]::ASCII.GetBytes('new'), 0, 3) } finally { $stream.Dispose() }
    if ($runner -and $fault -eq 'path') { $null = $zip.CreateEntry('../bad') }
    if ($runner -and $fault -eq 'duplicate') { $null = $zip.CreateEntry($member) }
    if (-not $runner -and $fault -eq 'case-duplicate') { $null = $zip.CreateEntry($member.ToUpperInvariant()) }
  } finally { $zip.Dispose() }
  $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $OutFile).Hash
  if ($runner -and $fault -eq 'checksum') { $hash = '0' * 64 }
  $mock.sums = "$hash  $asset"
  if ($runner -and $fault -eq 'sums') { $mock.sums += "`n$hash  $asset" }
}

function Test-Install($arch, $initial, $fault) {
  $case = "$arch $initial $fault"
  $env:PROCESSOR_ARCHITECTURE = $arch
  $root = Join-Path ([IO.Path]::GetTempPath()) ("gvx-test-" + [guid]::NewGuid())
  $install = Join-Path $root 'Program Files'
  $data = Join-Path $root 'Data'
  $live = @((Join-Path $install 'rungvx.exe'), (Join-Path $install 'gvx-actions-runner.exe'))
  $config = Join-Path $data 'demo.env'
  $params = @{ Name = 'demo'; InstallDir = $install; DataDir = $data }
  if ($fault -ne 'fresh') { $params.Version = 'v2'; $params.RungvxVersion = 'v1' }
  $mock = @{ status = $initial; path = 'previous path'; events = @(); acls = @{} }
  if ($fault -eq 'in-progress') { $mock.display = "gvx GitHub Actions runner (demo) [$([Guid]::NewGuid())]" }
  $mock.acls[$config] = 'original inherited permissions'
  $custom = "# custom`r`nGVX_RUNNER_NAME=demo  `r`n# no trailing newline"
  try {
    if ($initial -ne 'Absent') {
      New-Item -ItemType Directory -Path $install, $data | Out-Null
      foreach ($file in $live) { [IO.File]::WriteAllText($file, "old $file") }
      [IO.File]::WriteAllText($config, $custom)
      $before = (Get-FileHash -LiteralPath $live -Algorithm SHA256).Hash
    }
    $errorMessage = $null
    try { & $installer @params -WarningVariable warnings *> $null } catch { $errorMessage = $_.Exception.Message }
    if ($fault -eq 'rollback-file') {
      Assert ($errorMessage -eq 'Copy failed after writing') 'Lost the original install error'
      Assert ($mock.status -eq 'Stopped' -and $mock.events -notcontains 'start') 'Started mixed binaries'
      $backup = @(Get-ChildItem -LiteralPath $root -Recurse -Filter 'rungvx.exe.old')
      Assert ($backup.Count -eq 1) 'Missing backup'
      Assert ((Get-FileHash -LiteralPath $backup[0].FullName).Hash -eq $before[0]) 'Wrong backup'
      Assert ((Get-FileHash -LiteralPath $live[1]).Hash -eq $before[1]) 'Did not restore controller'
      $warning = $warnings -join ' '
      Assert ($warning.Contains($backup[0].DirectoryName) -and $warning -match 'manual recovery') 'Missing recovery advice'
      Write-Host "PASS $case"
      return
    }
    if ($fault -in 'sc', 'partial', 'concurrent', 'shared-bin', 'shared-env') {
      Assert ($errorMessage -and $mock.injected) 'No service configuration failure'
      if ($mock.otherFiles) {
        $state = if ($fault -eq 'concurrent') { 'Running' } else { 'Stopped' }
        Assert ($mock.status -eq $state -and $mock.display -eq 'gvx GitHub Actions runner (demo)') 'Touched another service'
        foreach ($file in $mock.otherFiles) {
          Assert (Test-Path -LiteralPath $file) "Removed another installer's $file"
          Assert ([IO.File]::ReadAllText($file) -eq "other $file") "Overwrote another installer's $file"
        }
        Assert (-not ($mock.events -match '^(sc |start|stop|acl|write)')) 'Changed a concurrent installation'
      } else {
        Assert ($mock.status -eq 'Absent') 'Failed first install left a service'
      }
      foreach ($file in ($live + $config)) {
        if ($file -notin $mock.otherFiles) { Assert (-not (Test-Path -LiteralPath $file)) 'Left a new file' }
      }
      if ($fault -eq 'partial') {
        $fault = 'retry'
        $mock.events = @()
        & $installer @params *> $null
        $settings = ($mock.events -match '^sc ') -join ','
        Assert ($settings -eq 'sc config,sc sidtype,sc failure,sc failureflag') 'Incomplete retry policy'
        Assert ($mock.status -eq 'Stopped') 'Retry should wait for credentials'
      }
      Write-Host "PASS $case"
      return
    }
    if ($fault -eq 'update') {
      Assert (-not $errorMessage) $errorMessage
      Assert ($mock.status -eq $initial) 'Service state changed'
      foreach ($file in $live) { Assert ([IO.File]::ReadAllText($file) -eq 'new') 'Missing update' }
      Assert ($mock.path.Contains($live[1])) 'Service path was not updated'
      if ($initial -eq 'Running') {
        $expected = @(
          "fetch rungvx-v1-windows-$arch.zip", 'fetch SHA256SUMS'
          "fetch gvx-actions-runner-v2-windows-$arch.zip", 'fetch SHA256SUMS'
          'version rungvx.exe', 'version gvx-actions-runner.exe'
          'stop', 'write rungvx.exe', 'write gvx-actions-runner.exe', 'configure'
        )
        Assert (($mock.events[0..9] -join ',') -eq ($expected -join ',')) 'Update order'
        Assert ($mock.events[-1] -eq 'start') 'No restart after update'
      } else {
        Assert (-not ($mock.events -match '^(start|stop)$')) 'Unexpected service state change'
      }
    } elseif ($fault -eq 'fresh') {
      Assert (-not $errorMessage) $errorMessage
      Assert ($mock.events -contains 'fetch RUNGVX_VERSION') 'No pinned release lookup'
      Assert ($mock.status -eq 'Stopped') 'New service should wait for credentials'
      Assert ($mock.startType -eq 'delayed-auto') 'New service startup was not configured'
      Assert ($mock.display -eq 'gvx GitHub Actions runner (demo)') 'Wrong service display name'
      $restricted = '/inheritance:r|/grant:r|*S-1-5-32-544:F|*S-1-5-18:F|NT SERVICE\gvx-actions-runner-demo:R'
      Assert ($mock.acls[$config] -eq $restricted) 'New env permissions were not restricted'
      Assert ((Get-Content -Raw $config) -match 'GVX_RUNNER_NAME=demo') 'Missing initial env file'
      foreach ($file in $live) { Assert ([IO.File]::ReadAllText($file) -eq 'new') 'Missing binary' }
      [IO.File]::WriteAllText($config, $custom)
      $local = Join-Path $root 'local.exe'
      [IO.File]::WriteAllText($local, 'local')
      & $installer @params -Binary $local *> $null
      Assert ($mock.status -eq 'Stopped') 'Rerun started a stopped service'
      Assert ([IO.File]::ReadAllText($live[1]) -eq 'local') 'Local build was not installed'
    } else {
      Assert ($null -ne $errorMessage) 'Expected installation to fail'
      if ($fault -in 'replace', 'restart', 'config', 'cache-acl') {
        Assert $mock.injected $errorMessage
        Assert ($mock.events -contains 'write rungvx.exe') 'First replacement never happened'
      } else {
        $expected = @{
          download = 'Download failed'; checksum = 'Checksum mismatch'; path = 'Invalid ZIP path'
          layout = 'Missing or empty ZIP entry'; duplicate = 'Duplicate ZIP entry'; sums = 'Expected one checksum'
          'case-duplicate' = 'Duplicate ZIP entry'
          'in-progress' = 'installation in progress'
        }
        Assert ($errorMessage -match $expected[$fault]) $errorMessage
        Assert (-not ($mock.events -match '^(stop|start|write|configure|sc)')) 'Changed live installation before validation'
      }
      Assert ($mock.status -eq $initial) 'Service state changed'
      Assert ($mock.path -eq 'previous path') 'Service path changed'
      Assert ($mock.acls[$config] -eq 'original inherited permissions') 'Env permissions changed'
      $after = (Get-FileHash -LiteralPath $live -Algorithm SHA256).Hash
      Assert (($before -join ',') -eq ($after -join ',')) 'Binary hashes changed'
    }
    Assert ([BitConverter]::ToString([IO.File]::ReadAllBytes($config)) -eq
      [BitConverter]::ToString([Text.Encoding]::UTF8.GetBytes($custom))) 'User env changed'
    Write-Host "PASS $case"
  } finally {
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
  }
}

function Test-Overlap($arch, $sharing) {
  $case = "$arch overlap $sharing"
  $env:PROCESSOR_ARCHITECTURE = $arch
  $root = Join-Path ([IO.Path]::GetTempPath()) ("gvx-test-" + [guid]::NewGuid())
  $params = @{ Name = 'alpha'; InstallDir = Join-Path $root 'bin'; DataDir = Join-Path $root 'data' }
  $other = $params.Clone()
  if ($sharing -ne 'same') { $other.Name = 'beta' }
  if ($sharing -eq 'bin') { $other.DataDir = Join-Path $root 'other-data' }
  if ($sharing -eq 'data') { $other.InstallDir = Join-Path $root 'other-bin' }
  $fault = 'overlap'
  $mock = @{ status = 'Absent'; events = @(); acls = @{} }
  $logs = Join-Path $params.DataDir 'logs'
  $mock.acls[$logs] = 'original log access'
  $second = @{ status = 'Absent'; events = @(); acls = $mock.acls }
  try {
    $failure = $null
    try { & $installer @params *> $null } catch { $failure = $_.Exception.Message }
    Assert ($failure -eq 'Display name failed' -and $mock.status -eq 'Absent') 'First install did not roll back'
    Assert ($second.failure -match 'installation is in progress' -and -not $second.queried) 'Allowed a nested install'
    Assert ($mock.acls[$logs] -eq 'original log access') 'Failed to restore log access'
    Assert (-not (Get-ChildItem -LiteralPath $root -Recurse -File)) 'Failed install left files'
    if ($sharing -eq 'both') { Assert ($mock.probe -eq 0) 'Another process entered during rollback' }

    # The first failure must release the lock and let the second service install normally.
    $fault = 'retry'
    $mock = $second
    & $installer @other *> $null
    Assert ($mock.status -eq 'Stopped') 'Retry should wait for credentials'
    foreach ($exe in 'rungvx.exe', 'gvx-actions-runner.exe') {
      Assert (Test-Path -LiteralPath (Join-Path $other.InstallDir $exe)) "Retry lost $exe"
    }
    Assert (Test-Path -LiteralPath (Join-Path $other.DataDir "$($other.Name).env")) 'Retry lost env'
    Assert ($mock.acls[(Join-Path $other.DataDir 'logs')] -match "gvx-actions-runner-$($other.Name):") 'Retry lost log access'
    Write-Host "PASS $case"
  } finally {
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
  }
}

if ($ProbeId -ne [guid]::Empty) {
  $case = 'cross-process overlap'
  $root = Join-Path ([IO.Path]::GetTempPath()) ("gvx-test-" + [guid]::NewGuid())
  $mock = @{ status = 'Absent'; events = @(); acls = @{} }
  try {
    foreach ($remove in $false, $true) {
      $failure = $null
      try { & $installer -Name probe -InstallDir $root -DataDir $root -Uninstall:$remove *> $null }
      catch { $failure = $_.Exception.Message }
      Assert ($failure -match 'installation is in progress' -and -not $mock.queried) 'Read shared state while busy'
    }
  } finally {
    Remove-Item -LiteralPath $root -Recurse -Force -ErrorAction SilentlyContinue
  }
  return
}

$originalArch = $env:PROCESSOR_ARCHITECTURE
try {
  foreach ($arch in 'AMD64', 'ARM64') {
    foreach ($fault in 'download', 'checksum', 'path', 'layout', 'duplicate', 'case-duplicate', 'replace', 'config', 'restart', 'cache-acl', 'update', 'sums') {
      Test-Install $arch Running $fault
    }
    Test-Install $arch Stopped replace
    Test-Install $arch Stopped update
    Test-Install $arch Stopped in-progress
    Test-Install $arch Running rollback-file
    Test-Install $arch Absent partial
    Test-Install $arch Absent concurrent
    Test-Install $arch Absent shared-bin
    Test-Install $arch Absent shared-env
    Test-Install $arch Absent sc
    Test-Install $arch Absent fresh
    foreach ($sharing in 'both', 'bin', 'data', 'same') { Test-Overlap $arch $sharing }
  }
} finally { $env:PROCESSOR_ARCHITECTURE = $originalArch }
