# 阶段 0 握手基线可复现脚本
#
# 目的：在复制闭包落地前，先固定上游 hornet-base 的握手与 wire 测试日志，
# 作为 hbs/9 改造前的对照。hbs/9 的 app_version 与错误帧 reason 用例在阶段 2
# 随复制闭包加入；本脚本不修改上游。
#
# 用法：
#   powershell -ExecutionPolicy Bypass -File .\tools\spike\handshake\run.ps1
#   powershell -ExecutionPolicy Bypass -File .\tools\spike\handshake\run.ps1 -BaseRepo "E:\Coder\hornet-base"

param(
    [string]$BaseRepo = "E:\Coder\hornet-base"
)

$ErrorActionPreference = "Stop"

if (-not (Test-Path $BaseRepo)) {
    Write-Error "hornet-base 不存在: $BaseRepo"
    exit 2
}

$log = Join-Path $env:TEMP ("hornet-handshake-spike-{0}.log" -f (Get-Date -Format "yyyyMMdd-HHmmss"))
Push-Location $BaseRepo
try {
    Write-Output "repo: $BaseRepo"
    Write-Output "log : $log"
    go test ./internal/l1/handshake ./internal/l2/wire -run "Test" -v 2>&1 | Tee-Object -FilePath $log
    if ($LASTEXITCODE -ne 0) {
        Write-Error "握手基线测试失败，详见 $log"
        exit $LASTEXITCODE
    }
    Write-Output "PASS: 握手基线测试通过"
}
finally {
    Pop-Location
}
