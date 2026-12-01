#!/usr/bin/env bash
# 构建璇玑网关闭门二进制：注入 buildDate 版本号（替代手写 -ldflags）
# 用法: ./scripts/build.sh [VERSION]  默认 VERSION=当天日期 2026-08-11
# 产物: xuanji-server（当前目录）
#
# 本地固定分支：restore-codebuddy（codebuddy 厂商账号池私有分支）。
# 编译前强制切回该分支，避免在 main 上误编出「无账号池」的二进制。
set -e
cd "$(dirname "$0")/.."

BRANCH="restore-codebuddy"
CUR="$(git rev-parse --abbrev-ref HEAD)"
if [ "$CUR" != "$BRANCH" ]; then
  echo "=== 当前分支 $CUR，切回固定分支 $BRANCH ==="
  git checkout "$BRANCH"
fi

VERSION="${1:-$(date +%Y-%m-%d)}"
echo "=== buildDate=$VERSION (branch=$BRANCH) ==="
go build -ldflags "-X main.buildDate=$VERSION" -o xuanji-server ./cmd/server
echo "=== BUILD OK ==="
ls -la xuanji-server
echo "验证: ./xuanji-server --version 或 curl http://127.0.0.1:3002/healthz 看 build_date"
