# 便捷入口：判据只在 tools/ci/check.sh 与门禁工具里定义，这里只做转发。
#
# Windows 上没有 make 时，直接用 Git Bash 跑 `sh tools/ci/check.sh`，判据相同。

.PHONY: check check-race commit-lint

check:
	sh tools/ci/check.sh

check-race:
	RACE=1 sh tools/ci/check.sh

commit-lint:
	python3 tools/ci/commit_lint.py
