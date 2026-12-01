# 阶段 0 握手可复现脚本（hbs/9）
#
# 一次运行给出三组可复现证据，日志落盘后可据此判 G-01 的握手部分：
#   1. 上游 hornet-base 的 handshake / wire 测试（hbs/8 对照基线，不修改上游）；
#   2. 本项目复制闭包 internal/basecopy 的构建（证明复制后可编译；闭包不含测试文件，行为一致性归 G-01）；
#   3. F-10 的 hbs/9 差异回归（ProtoVersion、hello app_version、错误帧 reason；min_client_version 属阶段 2）。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File .\tools\spike\handshake\run.ps1
#   powershell -ExecutionPolicy Bypass -File .\tools\spike\handshake\run.ps1 -BaseRepo "E:\Coder\hornet-base"

param(
    [string]$BaseRepo = "E:\Coder\hornet-base",
    [string]$Repo = (Resolve-Path (Join-Path $PSScriptRoot "..\..\..")).Path
)

$ErrorActionPreference = "Stop"
$log = Join-Path $env:TEMP ("hornet-handshake-{0}.log" -f (Get-Date -Format "yyyyMMdd-HHmmss"))

if (-not (Test-Path $BaseRepo)) { Write-Error "hornet-base 不存在: $BaseRepo"; exit 2 }

Write-Output "== 上游 hbs/8 对照 =="
Push-Location $BaseRepo
try {
    go test ./internal/l1/handshake ./internal/l2/wire 2>&1 | Tee-Object -FilePath $log -Append
    if ($LASTEXITCODE -ne 0) { Write-Error "上游对照测试失败，详见 $log"; exit $LASTEXITCODE }
}
finally { Pop-Location }

Write-Output "== 复制闭包 basecopy（构建与逐字一致性由 G-01 判，闭包不含测试文件） =="
Push-Location $Repo
try {
    go build ./internal/basecopy/... 2>&1 | Tee-Object -FilePath $log -Append
    if ($LASTEXITCODE -ne 0) { Write-Error "复制闭包构建失败，详见 $log"; exit $LASTEXITCODE }

    Write-Output "== F-10 hbs/9 回归 =="
    go test -v ./patches/F-10-hbs9 2>&1 | Tee-Object -FilePath $log -Append
    if ($LASTEXITCODE -ne 0) { Write-Error "hbs/9 回归失败，详见 $log"; exit $LASTEXITCODE }
}
finally { Pop-Location }

Write-Output "PASS: 上游对照 + 复制闭包 + hbs/9 回归通过；日志 $log"