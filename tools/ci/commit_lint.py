#!/usr/bin/env python3
"""校验提交信息是否符合 `docs/standards/engineering.md` §4.1。

CI 调用方式（推送区间）：

    python3 tools/ci/commit_lint.py --range <before>..<after>

本地调用方式（默认只查 HEAD）：

    python3 tools/ci/commit_lint.py
    python3 tools/ci/commit_lint.py --range HEAD~3..HEAD

规则：
1. subject 匹配 `type(scope): subject`，type 取自词表，scope 小写；
2. subject 长度（字符数，不是字节数）不超过 72；
3. 正文至少一行说明动机，不能只有 Refs；
4. 正文末必须有 `Refs:` 行，且至少含一个 `F-/D-/G-/S-/A-` 编号或显式写 `none`；
5. `Merge` 与 `Revert` 提交按原样放行。
"""

import argparse
import re
import subprocess
import sys
import unicodedata

TYPES = {
    "feat", "fix", "refactor", "style", "test",
    "docs", "chore", "build", "ci", "revert",
}

SUBJECT_RE = re.compile(r"^(?P<type>[a-z]+)(?:\((?P<scope>[a-z0-9._-]+)\))?: (?P<subject>\S.*)$")
REF_RE = re.compile(r"\b(?:F|D|G|S|A)-\d+\b|\bnone\b")
SKIP_PREFIXES = ("Merge ", "Revert ", "fixup!", "squash!")


def char_len(text: str) -> int:
    """按显示宽度近似计数：CJK 全角算 2，其余算 1。"""
    return sum(2 if unicodedata.east_asian_width(ch) in "WF" else 1 for ch in text)


def commits_in_range(rev_range: str) -> list[str]:
    cmd = ["git", "log", "--format=%H", rev_range]
    out = subprocess.run(cmd, capture_output=True, text=True, check=True).stdout
    return [line for line in out.splitlines() if line.strip()]


def message_of(sha: str) -> str:
    return subprocess.run(
        ["git", "log", "-1", "--format=%B", sha],
        capture_output=True, text=True, check=True,
    ).stdout.rstrip("\n")


def lint(sha: str) -> list[str]:
    body = message_of(sha)
    lines = body.splitlines()
    if not lines:
        return ["提交信息为空"]

    subject = lines[0].strip()
    if subject.startswith(SKIP_PREFIXES):
        return []

    problems: list[str] = []
    m = SUBJECT_RE.match(subject)
    if not m:
        problems.append("标题不符合 `type(scope): subject` 格式")
    else:
        if m.group("type") not in TYPES:
            problems.append(f"type `{m.group('type')}` 不在词表：{', '.join(sorted(TYPES))}")
        if m.group("scope") is None:
            problems.append("缺少 scope，例如 `fix(health): ...`")

    if not subject.startswith(SKIP_PREFIXES) and char_len(subject) > 72:
        problems.append(f"标题长度 {char_len(subject)} 超过 72")

    rest = [ln.strip() for ln in lines[1:]]
    refs_idx = [i for i, ln in enumerate(rest) if ln.startswith("Refs:")]
    if not refs_idx:
        problems.append("缺少 `Refs:` 尾行（无关联时写 `Refs: none`）")
    else:
        refs_line = rest[refs_idx[-1]]
        if not REF_RE.search(refs_line):
            problems.append("`Refs:` 行没有编号，也没有写 `none`")
        motivation = [ln for i, ln in enumerate(rest) if ln and i not in refs_idx]
        if not motivation:
            problems.append("正文没有说明动机，只有标题与 `Refs`")

    return problems


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--range", dest="rev_range", default="HEAD~1..HEAD",
                    help="git 版本区间，默认 HEAD~1..HEAD")
    args = ap.parse_args()

    shas = commits_in_range(args.rev_range)
    if not shas:
        print(f"commit_lint: {args.rev_range} 内没有提交，跳过")
        return 0

    failed = False
    for sha in shas:
        problems = lint(sha)
        short = subprocess.run(
            ["git", "log", "-1", "--format=%h %s", sha],
            capture_output=True, text=True, check=True,
        ).stdout.strip()
        if problems:
            failed = True
            print(f"FAIL {short}")
            for p in problems:
                print(f"     - {p}")
        else:
            print(f"ok   {short}")

    if failed:
        print("\ncommit_lint: 提交信息不合规，见 `docs/standards/engineering.md` §4.1", file=sys.stderr)
        return 1
    print(f"\ncommit_lint: {len(shas)} 条提交全部合规")
    return 0


if __name__ == "__main__":
    sys.exit(main())
