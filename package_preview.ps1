param(
    [string]$Version = "0.1.4-tokenizer-preview.1",
    [string]$OutDir = ""
)

$ErrorActionPreference = "Stop"
$root = Split-Path -Parent $MyInvocation.MyCommand.Path
if (-not $OutDir) { $OutDir = Join-Path $root "dist" }
New-Item -ItemType Directory -Force $OutDir | Out-Null

$name = "memvault-tokenizer-preview-v$Version"
$stage = Join-Path ([IO.Path]::GetTempPath()) ("mvpreview-" + [guid]::NewGuid().ToString("N"))
$linuxDir = Join-Path $stage "$name-linux-amd64"
$winDir = Join-Path $stage "$name-windows-amd64"
New-Item -ItemType Directory -Force $linuxDir, $winDir | Out-Null

$ldflags = "-s -w -X main.version=$Version"
$tags = "lius,jiebapurego"

Push-Location $root
try {
    $env:CGO_ENABLED = "0"
    $env:GOOS = "linux"
    $env:GOARCH = "amd64"
    go build -tags $tags -trimpath -ldflags $ldflags -o (Join-Path $linuxDir "memvault") .
    if ($LASTEXITCODE -ne 0) { throw "linux build failed" }

    $env:GOOS = "windows"
    $env:GOARCH = "amd64"
    go build -tags $tags -trimpath -ldflags $ldflags -o (Join-Path $winDir "memvault.exe") .
    if ($LASTEXITCODE -ne 0) { throw "windows build failed" }
} finally {
    Pop-Location
    Remove-Item Env:CGO_ENABLED, Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue
}

Copy-Item (Join-Path $root "bench\tokenizers\third_party\jieba\linux_amd64\libmv_jieba_ffi.so") $linuxDir
Copy-Item (Join-Path $root "bench\tokenizers\third_party\jieba\windows_amd64\mv_jieba_ffi.dll") $winDir
Copy-Item (Join-Path $root "bench\tokenizers\third_party\jieba\LICENSE-jieba-rs") $linuxDir
Copy-Item (Join-Path $root "bench\tokenizers\third_party\jieba\LICENSE-jieba-rs") $winDir
Copy-Item (Join-Path $root "docs\tokenizer-preview.md") (Join-Path $linuxDir "README.md")
Copy-Item (Join-Path $root "docs\tokenizer-preview.md") (Join-Path $winDir "README.md")

$tar = Join-Path $env:SystemRoot "System32\tar.exe"
& $tar -czf (Join-Path $OutDir "$name-linux-amd64.tar.gz") -C $stage "$name-linux-amd64"

$seven = "C:\Program Files\7-Zip\7z.exe"
if (Test-Path $seven) {
    Push-Location $stage
    try {
        & $seven a -tzip -mx=9 (Join-Path $OutDir "$name-windows-amd64.zip") "$name-windows-amd64" | Out-Null
    } finally {
        Pop-Location
    }
} else {
    Compress-Archive -Path $winDir -DestinationPath (Join-Path $OutDir "$name-windows-amd64.zip") -Force
}

$sums = Get-ChildItem $OutDir -File |
    Where-Object { $_.Name -like "$name-*" } |
    Sort-Object Name |
    ForEach-Object {
        $h = (Get-FileHash $_.FullName -Algorithm SHA256).Hash.ToLower()
        "$h  $($_.Name)"
    }
$sums | Set-Content (Join-Path $OutDir "$name-SHA256SUMS")

Remove-Item $stage -Recurse -Force
Get-ChildItem $OutDir -File | Where-Object { $_.Name -like "$name-*" } |
    Select-Object Name, Length | Format-Table -AutoSize
