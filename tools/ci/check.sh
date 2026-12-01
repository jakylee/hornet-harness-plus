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

echo '预检通过。'
