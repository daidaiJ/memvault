param(
    [string]$Version = "0.1.0",
    [string]$OutDir = ""
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
$src = Join-Path $root "third_party\jieba"
if (-not $OutDir) { $OutDir = Join-Path $root "dist" }
New-Item -ItemType Directory -Force $OutDir | Out-Null

$name = "memvault-jieba-ffi-v$Version"
$stage = Join-Path ([IO.Path]::GetTempPath()) ("mvjieba-" + [guid]::NewGuid().ToString("N"))
$pkg = Join-Path $stage $name
$linuxPkg = Join-Path $stage "$name-linux-amd64"
$winPkg = Join-Path $stage "$name-windows-amd64"

New-Item -ItemType Directory -Force $pkg, $linuxPkg, $winPkg | Out-Null
$common = @("README.md", "VERSION", "LICENSE-jieba-rs", "SHA256SUMS")
foreach ($d in @($pkg, $linuxPkg, $winPkg)) {
    foreach ($f in $common) { Copy-Item (Join-Path $src $f) $d }
    Copy-Item (Join-Path $src "include") $d -Recurse
}
Copy-Item (Join-Path $src "linux_amd64") $pkg -Recurse
Copy-Item (Join-Path $src "windows_amd64") $pkg -Recurse
Copy-Item (Join-Path $src "linux_amd64") $linuxPkg -Recurse
Copy-Item (Join-Path $src "windows_amd64") $winPkg -Recurse

$tar = Join-Path $env:SystemRoot "System32\tar.exe"
& $tar -czf (Join-Path $OutDir "$name-all-amd64.tar.gz") -C $stage $name
& $tar -czf (Join-Path $OutDir "$name-linux-amd64.tar.gz") -C $stage "$name-linux-amd64"
Compress-Archive -Path $winPkg -DestinationPath (Join-Path $OutDir "$name-windows-amd64.zip") -Force

$sums = Get-ChildItem $OutDir -File |
    Where-Object { $_.Name -like "$name-*" -and $_.Extension -ne ".sha256" } |
    Sort-Object Name |
    ForEach-Object {
        $h = (Get-FileHash $_.FullName -Algorithm SHA256).Hash.ToLower()
        "$h  $($_.Name)"
    }
$sums | Set-Content (Join-Path $OutDir "$name-SHA256SUMS")

Remove-Item $stage -Recurse -Force
Write-Output "wrote:"
Get-ChildItem $OutDir -File | Where-Object { $_.Name -like "$name-*" } |
    Select-Object Name, Length | Format-Table -AutoSize
