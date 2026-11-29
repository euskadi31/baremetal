<#
  Smoke test for scripts/install.ps1 against a local fake release served over
  HTTP. Needs PowerShell (pwsh or Windows PowerShell) and Go (to build a tiny
  fake baremetal.exe and a static file server). Runs on windows-latest in
  .github/workflows/platform.yml. Nothing outside a temp directory is touched.
#>
$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot
$install = Join-Path $PSScriptRoot 'install.ps1'
$work = Join-Path ([IO.Path]::GetTempPath()) ("bm-ps-test-" + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $work | Out-Null
$failures = 0
function Check([string]$name, [bool]$cond) {
  if ($cond) { Write-Host "ok   - $name" } else { Write-Host "FAIL - $name"; $script:failures++ }
}

# Tiny fake binary.
$src = Join-Path $work 'fake'
New-Item -ItemType Directory -Path $src | Out-Null
Set-Content -Path (Join-Path $src 'main.go') -Value @'
package main

import ("fmt"; "os"; "strings")

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" { fmt.Println("baremetal 0.2.0 (fake)"); return }
	fmt.Println("fake baremetal ran:", strings.Join(os.Args[1:], " "))
}
'@
Set-Content -Path (Join-Path $src 'go.mod') -Value "module fake`ngo 1.21`n"
Push-Location $src
& go build -o baremetal.exe .
Pop-Location

$arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
$dl = Join-Path $work 'site\dl\v0.2.0'
New-Item -ItemType Directory -Path $dl -Force | Out-Null
$archive = "baremetal_0.2.0_windows_$arch.zip"
Compress-Archive -Path (Join-Path $src 'baremetal.exe') -DestinationPath (Join-Path $dl $archive)
$sum = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $dl $archive)).Hash.ToLowerInvariant()
Set-Content -Path (Join-Path $dl 'checksums.txt') -Value "$sum  $archive"

$bad = Join-Path $work 'site\dl\v0.3.0-bad'
New-Item -ItemType Directory -Path $bad -Force | Out-Null
Copy-Item (Join-Path $dl $archive) (Join-Path $bad "baremetal_0.3.0-bad_windows_$arch.zip")
Set-Content -Path (Join-Path $bad 'checksums.txt') -Value ("0" * 64 + "  baremetal_0.3.0-bad_windows_$arch.zip")

$api = Join-Path $work 'site\api\repos\euskadi31\baremetal\releases'
New-Item -ItemType Directory -Path $api -Force | Out-Null
Set-Content -Path (Join-Path $api 'latest') -Value '{"tag_name": "v0.2.0"}'

# Static file server in Go (Go is needed anyway). Not python: on Windows
# runners `python3` can be the Microsoft Store alias, which serves nothing.
$srv = Join-Path $work 'srv'
New-Item -ItemType Directory -Path $srv | Out-Null
Set-Content -Path (Join-Path $srv 'main.go') -Value @'
package main

import (
	"net/http"
	"os"
	"strings"
)

func main() {
	files := http.FileServer(http.Dir(os.Args[2]))
	http.ListenAndServe("127.0.0.1:"+os.Args[1], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json")
		}
		files.ServeHTTP(w, r)
	}))
}
'@
Set-Content -Path (Join-Path $srv 'go.mod') -Value "module srv`ngo 1.21`n"
Push-Location $srv
& go build -o fileserver.exe .
Pop-Location

$port = 38000 + (Get-Random -Maximum 1000)
$server = Start-Process -FilePath (Join-Path $srv 'fileserver.exe') -ArgumentList @("$port", '.') -WorkingDirectory (Join-Path $work 'site') -PassThru -WindowStyle Hidden

$up = $false
for ($i = 0; $i -lt 60 -and -not $up; $i++) {
  try { Invoke-WebRequest -UseBasicParsing -Uri "http://127.0.0.1:$port/api/repos/euskadi31/baremetal/releases/latest" | Out-Null; $up = $true }
  catch { Start-Sleep -Milliseconds 500 }
}
if (-not $up) { throw "fake release server did not start on port $port" }

$env:BAREMETAL_API_BASE = "http://127.0.0.1:$port/api"
$env:BAREMETAL_RELEASE_BASE = "http://127.0.0.1:$port/dl"

try {
  $bin = Join-Path $work 'bin'
  & $install -BinDir $bin
  Check 'latest release installed' (Test-Path (Join-Path $bin 'baremetal.exe'))
  Check 'installed binary runs' (((& (Join-Path $bin 'baremetal.exe') version) -join '') -match 'baremetal 0.2.0')

  & $install -BinDir $bin -Version v0.2.0
  Check 'previous binary kept on reinstall' (Test-Path (Join-Path $bin 'baremetal.exe.previous'))

  $bin2 = Join-Path $work 'bin2'
  $threw = $false
  try { & $install -BinDir $bin2 -Version v0.3.0-bad } catch { $threw = $true }
  Check 'checksum mismatch rejected' $threw
  Check 'nothing installed after mismatch' (-not (Test-Path (Join-Path $bin2 'baremetal.exe')))

  $bin3 = Join-Path $work 'bin3'
  & $install -BinDir $bin3 -DryRun | Out-Null
  Check 'dry run installs nothing' (-not (Test-Path (Join-Path $bin3 'baremetal.exe')))

  $threw = $false
  try { & $install -BinDir $bin3 -Version 'v1;calc' -DryRun } catch { $threw = $true }
  Check 'malicious version rejected' $threw

  $bin4 = Join-Path $work 'bin4'
  $out = (& $install -BinDir $bin4 -Run init, --github, https://github.com/o/r) -join "`n"
  Check 'arguments passed to baremetal' ($out -match [regex]::Escape('fake baremetal ran: init --github https://github.com/o/r'))
  if ($out -notmatch 'fake baremetal ran') { Write-Host "  output was: $out" }
} finally {
  Stop-Process -Id $server.Id -Force -ErrorAction SilentlyContinue
  Remove-Item -LiteralPath $work -Recurse -Force -ErrorAction SilentlyContinue
}

if ($failures -gt 0) { Write-Host "install.ps1 smoke test: $failures failure(s)"; exit 1 }
Write-Host 'install.ps1 smoke test: all checks passed'
