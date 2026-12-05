$ErrorActionPreference = "Stop"

$root = $PSScriptRoot
$outDir = Join-Path $root "build"
New-Item -ItemType Directory -Force -Path $outDir | Out-Null

$version = "dev"
try {
    $gitVer = (& git describe --tags --always --dirty 2>$null)
    if ($LASTEXITCODE -eq 0 -and -not [string]::IsNullOrWhiteSpace($gitVer)) {
        $version = $gitVer.Trim()
    }
} catch {}

$targets = @(
    @{ GOOS = "windows"; GOARCH = "amd64"; Output = "robot.exe" },
    @{ GOOS = "linux";   GOARCH = "amd64"; Output = "robot" }
)

Push-Location $root
try {
    foreach ($target in $targets) {
        $dest = Join-Path $outDir $target.Output
        Write-Host "正在编译 $($target.GOOS)/$($target.GOARCH) ($version) -> $dest"
        $env:CGO_ENABLED = "0"
        $env:GOOS = $target.GOOS
        $env:GOARCH = $target.GOARCH
        & go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$version" -o $dest .
        if ($LASTEXITCODE -ne 0) {
            exit $LASTEXITCODE
        }
    }
} finally {
    Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue
    Pop-Location
}

Copy-Item -Path (Join-Path $root "config.example.yml") -Destination (Join-Path $outDir "config.example.yml") -Force
Write-Host "已同步配置模板 -> $(Join-Path $outDir 'config.example.yml')"

$dataDir = Join-Path $outDir "data"
$logsDir = Join-Path $dataDir "logs"
New-Item -ItemType Directory -Force -Path $dataDir, $logsDir | Out-Null
Write-Host "已准备运行数据目录 -> $dataDir"

$runtimeConfig = Join-Path $outDir "config.yml"
if (-not (Test-Path $runtimeConfig)) {
    Write-Host "提示: 首次运行前请复制 build\config.example.yml 为 build\config.yml 并填写实际配置。"
}
