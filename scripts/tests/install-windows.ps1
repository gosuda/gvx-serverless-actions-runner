# Exercise the standalone installer with real ZIP files, isolated paths and a fake SCM.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
Add-Type -AssemblyName System.IO.Compression.FileSystem
$source = Get-Content -Raw -LiteralPath (Join-Path $PSScriptRoot '../install-windows.ps1')
# Substitute only the elevation check and launching a fixture .exe.
$source = $source -replace '(?s)\$principal = .*?\n}', ''
$source = $source -replace '& (\(Join-Path [^)]*\)|\$\w+) version', 'Test-Version $1'
$installer = [scriptblock]::Create($source)

function Assert($condition, $message) {
  if (-not $condition) { throw "$case - $message. Events: $($mock.events -join ', ')" }
}

function Get-WindowsOptionalFeature { @{ State = 'Enabled' } }
function Unblock-File { process {} }
function Test-Version($path) {
  $mock.events += "version $(Split-Path -Leaf $path)"
  Assert ((Get-Content -Raw -LiteralPath $path) -in 'new', 'local') 'Unexpected binary'
  $global:LASTEXITCODE = 0
}
function sc.exe {
  $mock.events += "sc $($args[0])"
  if ($fault -eq 'sc' -and $args[0] -eq 'sidtype') {
    $mock.injected = $true
    $global:LASTEXITCODE = 1
    return
  }
  if ($args[0] -eq 'delete') { $mock.status = 'Absent' }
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
  if ($mock.status -eq 'Absent') { return }
  $svc = [pscustomobject]@{ Status = $mock.status; DisplayName = $mock.display }
  $svc | Add-Member ScriptMethod WaitForStatus {
    param($expected, $timeout)
    Assert ($mock.status -eq $expected) "Expected $expected"
  }
  return $svc
}
function New-Service($Name, $BinaryPathName, $DisplayName) {
  $mock.events += 'create'
  $mock.path = $BinaryPathName
  $mock.status = 'Stopped'
  $mock.display = $DisplayName
  if ($fault -in 'partial', 'concurrent') {
    $mock.injected = $true
    if ($fault -eq 'concurrent') {
      $mock.display = 'gvx GitHub Actions runner (demo)'
      $mock.status = 'Running'
    }
    throw 'Service creation failed after registration'
  }
}
function Set-Service($Name, $DisplayName) { $mock.display = $DisplayName }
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
  Microsoft.PowerShell.Management\Copy-Item -LiteralPath $Path -Destination $Destination -Force:$Force
  if ($Destination -in $live) {
    $mock.events += "write $(Split-Path -Leaf $Destination)"
    if ($fault -eq 'replace' -and $Destination -eq $live[1] -and -not $mock.injected) {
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
    try { & $installer @params *> $null } catch { $errorMessage = $_.Exception.Message }
    if ($fault -in 'sc', 'partial', 'concurrent') {
      Assert ($errorMessage -and $mock.injected) 'No service configuration failure'
      if ($fault -eq 'concurrent') {
        Assert ($mock.status -eq 'Running' -and $mock.display -eq 'gvx GitHub Actions runner (demo)') 'Touched another service'
        Assert (-not ($mock.events -match '^(sc |start|stop|acl)')) 'Changed a concurrent installation'
      } else {
        Assert ($mock.status -eq 'Absent') 'Failed first install left a service'
      }
      foreach ($file in ($live + $config)) { Assert (-not (Test-Path -LiteralPath $file)) 'Left a new file' }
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

$originalArch = $env:PROCESSOR_ARCHITECTURE
try {
  foreach ($arch in 'AMD64', 'ARM64') {
    foreach ($fault in 'download', 'checksum', 'path', 'layout', 'duplicate', 'replace', 'config', 'restart', 'cache-acl', 'update', 'sums') {
      Test-Install $arch Running $fault
    }
    Test-Install $arch Stopped replace
    Test-Install $arch Stopped update
    Test-Install $arch Absent partial
    Test-Install $arch Absent concurrent
    Test-Install $arch Absent sc
    Test-Install $arch Absent fresh
  }
} finally { $env:PROCESSOR_ARCHITECTURE = $originalArch }
