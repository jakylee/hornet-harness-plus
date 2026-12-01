#!/bin/sh
# 本地预检：与 CI 用同一条判据，不因环境软化。
#
# 用法：
#   sh tools/ci/check.sh          # 格式、vet、staticcheck、单测、四门
#   RACE=1 sh tools/ci/check.sh   # 追加 -race（需 CGO 与 gcc；Windows 无 CGO 时跳过）
#
# 为什么把命令收进脚本：预检散落在规范、证据文档与记忆里，靠记忆执行必然漏项。
set -eu

cd "$(dirname "$0")/../.."

if ! command -v staticcheck >/dev/null 2>&1; then
    echo '缺 staticcheck。安装（版本与 CI 一致）：' >&2
    echo '  go install honnef.co/go/tools/cmd/staticcheck@2024.1.1' >&2
    echo '并把 $(go env GOPATH)/bin 加进 PATH。' >&2
    exit 1
fi

# 版本必须与 CI 钉死的版本一致：不同版本的检查集合不同，本机换一版就等于换了判据。
# 教训（2026-12-01）：本机 PATH 里是 2026.2.2，CI 用 2024.1.1；2024.1.1 会报 SA5011，
# 新版本不报，"本机全绿"因此在推上去之前是假的。
SC_WANT='2024.1.1'
SC_HAVE="$(staticcheck -version 2>/dev/null | awk '{print $2}' | sed 's/^v//')"
if [ "$SC_HAVE" != "$SC_WANT" ]; then
    echo "staticcheck 版本不符：本机 ${SC_HAVE:-未知}，CI 用 $SC_WANT" >&2
    echo "  go install honnef.co/go/tools/cmd/staticcheck@$SC_WANT" >&2
    exit 1
fi

# staticcheck 不在复制区生效：internal/basecopy/ 的字节以源快照为准（A-06），
# 上游本身带 U1000/ST1011 之类告警，改它会直接破坏 G-01 的逐字比对。
COPY_FREE_PKGS='./cmd/... ./internal/harness/... ./tools/... ./patches/...'

echo '== gofmt（非复制区）=='
unformatted="$(gofmt -l cmd internal/harness patches tools)"
if [ -n "$unformatted" ]; then
    echo "$unformatted"
    echo 'gofmt: 以上文件未格式化' >&2
    exit 1
fi

echo '== go vet =='
go vet ./...

echo '== staticcheck（非复制区）=='
# shellcheck disable=SC2086
staticcheck $COPY_FREE_PKGS

echo '== commit message（HEAD）=='
# 提交信息校验此前只在 CI 跑，结果是"推上去才发现 Refs 行不合规"（2026-12-01：一条 style 提交
# 只写了任务号，缺少 F-/D-/G-/S-/A- 编号，远程红）。本机有 python 就一起查。
if command -v python3 >/dev/null 2>&1; then
    PY=python3
elif command -v python >/dev/null 2>&1; then
    PY=python
else
    echo '（跳过：本机没有 python，提交信息由 CI 的 commit-lint 把关）'
    PY=''
fi
if [ -n "$PY" ]; then
    "$PY" tools/ci/commit_lint.py
fi

echo '== 交叉编译（CI 的 GOOS）=='
# CI 跑在 Ubuntu 上，本机是 Windows：只在一边编译会漏掉「平台文件声明冲突」这类错误
# （2026-12-01：fsacl 在非 Windows 上重复声明 Harden 函数，本地全绿、远程七个作业一起红）。
GOOS=linux GOARCH=amd64 go build ./...

echo '== go test =='
if [ "${RACE:-0}" = "1" ]; then
    go test -race ./internal/... ./cmd/... ./patches/...
else
    go test ./internal/... ./cmd/... ./patches/...
fi

echo '== 门禁 =='
go run ./tools/gate/g00_docs
go run ./tools/gate/g01_contract -mode=ci
go run ./tools/gate/g02_slice
go run ./tools/gate/g03_lifecycle
go run ./tools/gate/g04_turn
go run ./tools/gate/g05_model
go run ./tools/gate/g12_extension

echo '预检通过。'
