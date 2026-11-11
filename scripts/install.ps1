<#
.SYNOPSIS
  Baremetal installer for Windows (PowerShell 5.1+ and PowerShell 7).

.DESCRIPTION
  1. detects the CPU architecture (amd64 or arm64)
  2. resolves a published GitHub release of euskadi31/baremetal
  3. downloads the matching .zip archive and checksums.txt to a temporary directory
  4. VERIFIES the archive SHA-256 against checksums.txt (aborts on any mismatch)
  5. installs baremetal.exe into %LOCALAPPDATA%\Baremetal\bin (or -BinDir), keeping
     the previous binary as baremetal.exe.previous
  6. optionally runs baremetal with the arguments given after -Run

  It never needs administrator rights, never edits PATH unless you pass -AddToPath,
  and never installs or starts a service. See docs/installation.md for the exact
  list of changes. Releases are not code-signed; integrity comes from the checksum
  published next to the archive over HTTPS.

.PARAMETER Version
  Release tag such as v0.1.0 (default: latest).

.PARAMETER BinDir
  Install directory (default: $env:LOCALAPPDATA\Baremetal\bin).

.PARAMETER DryRun
  Show what would happen; download and change nothing.

.PARAMETER NoInit
  Do not run baremetal after installing, even if -Run arguments are given.

.PARAMETER AddToPath
  Add BinDir to your *user* PATH (not machine PATH).

.PARAMETER Run
  Arguments passed to baremetal after installation, e.g. -Run init,--github,https://github.com/OWNER/REPO

.EXAMPLE
  irm https://baremetal.tools/install.ps1 | iex

.EXAMPLE
  & ([scriptblock]::Create((irm https://baremetal.tools/install.ps1))) -Version v0.1.0 -Run init,--github,https://github.com/OWNER/REPO

.EXAMPLE
  & ([scriptblock]::Create((irm https://baremetal.tools/install.ps1))) -Run join,--controller,HOST:PORT,--token,TOKEN
#>
[CmdletBinding()]
param(
  [string]$Version = '',
  [string]$BinDir = '',
  [switch]$DryRun,
  [switch]$NoInit,
  [switch]$AddToPath,
  [string[]]$Run = @()
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
# Older Windows PowerShell defaults to TLS 1.0/1.1, which GitHub rejects.
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
$ProgressPreference = 'SilentlyContinue' # Invoke-WebRequest is far slower with the progress bar

$Repo = 'euskadi31/baremetal'
$ApiBase = if ($env:BAREMETAL_API_BASE) { $env:BAREMETAL_API_BASE } else { 'https://api.github.com' }
$ReleaseBase = if ($env:BAREMETAL_RELEASE_BASE) { $env:BAREMETAL_RELEASE_BASE } else { "https://github.com/$Repo/releases/download" }

function Fail([string]$Message) { throw "baremetal install: $Message" }

# ---- platform -----------------------------------------------------------------

$rawArch = if ($env:BAREMETAL_ARCH) { $env:BAREMETAL_ARCH } elseif ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
switch -Regex ($rawArch) {
  '^(AMD64|x86_64|amd64)$' { $Arch = 'amd64'; break }
  '^(ARM64|arm64|aarch64)$' { $Arch = 'arm64'; break }
  default { Fail "unsupported CPU architecture '$rawArch' (supported: amd64, arm64)" }
}

# ---- version ------------------------------------------------------------------

if (-not $Version) {
  Write-Host 'Resolving the latest Baremetal release...'
  try {
    $meta = Invoke-RestMethod -Uri "$ApiBase/repos/$Repo/releases/latest" -Headers @{ 'User-Agent' = 'baremetal-installer' }
  } catch {
    Fail "could not query the latest release. No release may be published yet, or GitHub is unreachable. Retry with -Version vX.Y.Z (see https://github.com/$Repo/releases). Details: $($_.Exception.Message)"
  }
  $Version = [string]$meta.tag_name
  if (-not $Version) { Fail 'could not determine the latest release tag; retry with -Version vX.Y.Z' }
}
if ($Version -match '^\d') { $Version = "v$Version" }
if ($Version -notmatch '^v\d[A-Za-z0-9._+-]*$') { Fail "invalid version '$Version' (expected something like v0.1.0)" }

$Plain = $Version.Substring(1)
$Archive = "baremetal_${Plain}_windows_${Arch}.zip"
$ArchiveUrl = "$ReleaseBase/$Version/$Archive"
$SumsUrl = "$ReleaseBase/$Version/checksums.txt"

# ---- target -------------------------------------------------------------------

if (-not $BinDir) {
  if (-not $env:LOCALAPPDATA) { Fail 'LOCALAPPDATA is not set; pass -BinDir' }
  $BinDir = Join-Path $env:LOCALAPPDATA 'Baremetal\bin'
}
$Target = Join-Path $BinDir 'baremetal.exe'

Write-Host "Baremetal $Version for windows/$Arch"
Write-Host "  archive:  $ArchiveUrl"
Write-Host "  checksum: $SumsUrl"
Write-Host "  install:  $Target"

if ($DryRun) {
  Write-Host ''
  Write-Host 'Dry run: nothing was downloaded or changed.'
  if (Test-Path -LiteralPath $Target) { Write-Host "An existing $Target would be kept as $Target.previous." }
  if ($Run.Count -gt 0 -and -not $NoInit) { Write-Host "Afterwards it would run: $Target $($Run -join ' ')" }
  return
}

# ---- do not clobber something that is not Baremetal ----------------------------

if (Test-Path -LiteralPath $Target) {
  $item = Get-Item -LiteralPath $Target
  if ($item.PSIsContainer -or $item.LinkType) { Fail "$Target exists and is not a regular file; refusing to overwrite it" }
  $out = ''
  try { $out = (& $Target version 2>$null) -join "`n" } catch { $out = '' }
  if ($out -notmatch '(?i)baremetal') { Fail "$Target exists but does not look like Baremetal; refusing to overwrite it (use -BinDir to install elsewhere)" }
}

# ---- download and verify --------------------------------------------------------

$Tmp = Join-Path ([IO.Path]::GetTempPath()) ("baremetal-install-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $Tmp | Out-Null
try {
  Write-Host 'Downloading...'
  try { Invoke-WebRequest -UseBasicParsing -Uri $ArchiveUrl -OutFile (Join-Path $Tmp $Archive) }
  catch { Fail "download failed: $ArchiveUrl (does release $Version exist for windows/${Arch}?)" }
  try { Invoke-WebRequest -UseBasicParsing -Uri $SumsUrl -OutFile (Join-Path $Tmp 'checksums.txt') }
  catch { Fail "download failed: $SumsUrl" }

  # checksums.txt lines look like: "<sha256>  <file name>"
  $expected = $null
  foreach ($line in Get-Content -LiteralPath (Join-Path $Tmp 'checksums.txt')) {
    $parts = $line.Trim() -split '\s+', 2
    if ($parts.Count -eq 2 -and ($parts[1].TrimStart('*') -eq $Archive)) { $expected = $parts[0].ToLowerInvariant(); break }
  }
  if (-not $expected) { Fail "no checksum for $Archive in checksums.txt; refusing to install an unverified binary" }
  $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $Tmp $Archive)).Hash.ToLowerInvariant()
  if ($expected -ne $actual) { Fail "checksum mismatch for ${Archive}: expected $expected, got $actual. Nothing was installed." }
  Write-Host "Checksum verified (sha256 $actual)."

  # Extract only baremetal.exe: open the zip and copy that single entry (no path traversal possible).
  Add-Type -AssemblyName System.IO.Compression.FileSystem
  $zip = [IO.Compression.ZipFile]::OpenRead((Join-Path $Tmp $Archive))
  try {
    $entry = $zip.Entries | Where-Object { $_.FullName -eq 'baremetal.exe' } | Select-Object -First 1
    if (-not $entry) { Fail "the archive does not contain baremetal.exe" }
    [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, (Join-Path $Tmp 'baremetal.exe'), $true)
  } finally { $zip.Dispose() }

  # The binary must run before it replaces anything.
  $v = (& (Join-Path $Tmp 'baremetal.exe') version 2>$null) -join "`n"
  if ($v -notmatch '(?i)baremetal') { Fail 'the downloaded binary does not run on this system' }

  # ---- install ----------------------------------------------------------------

  New-Item -ItemType Directory -Force -Path $BinDir | Out-Null
  $Staged = Join-Path $BinDir (".baremetal.new." + [Guid]::NewGuid().ToString('N') + '.exe')
  Copy-Item -LiteralPath (Join-Path $Tmp 'baremetal.exe') -Destination $Staged
  if (Test-Path -LiteralPath $Target) {
    Copy-Item -LiteralPath $Target -Destination "$Target.previous" -Force
    Write-Host "Previous binary kept as $Target.previous"
  }
  Move-Item -LiteralPath $Staged -Destination $Target -Force
} finally {
  Remove-Item -LiteralPath $Tmp -Recurse -Force -ErrorAction SilentlyContinue
}

Write-Host ("Installed: " + ((& $Target version 2>$null) | Select-Object -First 1))

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
$onPath = ($userPath -split ';') -contains $BinDir
if (-not $onPath) {
  if ($AddToPath) {
    $newPath = if ($userPath) { "$userPath;$BinDir" } else { $BinDir }
    [Environment]::SetEnvironmentVariable('Path', $newPath, 'User')
    Write-Host "Added $BinDir to your user PATH. Open a new terminal to pick it up."
  } else {
    Write-Host ''
    Write-Host "Note: $BinDir is not on your PATH. Re-run with -AddToPath, or add it yourself."
  }
}

# ---- hand over ----------------------------------------------------------------

if ($Run.Count -gt 0 -and -not $NoInit) {
  Write-Host ''
  Write-Host "Running: baremetal $($Run -join ' ')"
  & $Target @Run
  # Not `exit`: that would close the caller's session when run through iex.
  if ($LASTEXITCODE -ne 0) { Fail "baremetal $($Run -join ' ') exited with code $LASTEXITCODE" }
  return
}

Write-Host ''
Write-Host 'Next steps:'
Write-Host "  $Target init --github https://github.com/OWNER/REPO     # first machine"
Write-Host "  $Target join --controller HOST:PORT --token TOKEN        # add a machine to an existing fleet"
