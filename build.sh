#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 plainfate <https://github.com/plainfate>
# ============================================================
# IotaPanel 构建脚本
#
# 步骤：
#   1. 编译示例插件（Go 插件 → 单个二进制；任意语言插件均可）
#      产物写入 internal/embed/plugins/，编译期内嵌进核心二进制
#   2. 编译面板核心 → bin/panel（单一自包含二进制）
#
# 环境变量:
#   PLUGINS  参与内嵌的插件列表（空格分隔）。
#            默认含全部插件；Windows 目标需排除依赖 unix 系统调用的插件，
#            由 package.sh 按平台传入，例如: PLUGINS="hello"
# ============================================================
set -euo pipefail
cd "$(dirname "$0")"

GO="${GO:-go}"
OUT=bin

# 默认插件（Linux/macOS 全量；Windows 目标由 package.sh 显式传入）
# firewall / database / docker 是 M3 的 Linux 专用插件（能三平台编译，但只在 Linux 上有意义），
# 发布包只放 linux 行；这里收进默认列表，是为了本地开发版与 linux 发布版插件集一致。
PLUGINS="${PLUGINS:-file-manager resource-monitor hello terminal https-front mcp-agent cron firewall database docker}"

echo "[1/4] 清理旧的内嵌插件包…"
rm -rf internal/embed/plugins
mkdir -p internal/embed/plugins
# .keep 是仓库跟踪的空文件：它保证干净 clone 上 go:embed all:plugins 有内容可嵌，
# 清理时顺手重建，避免每次构建都把工作区弄脏。
touch internal/embed/plugins/.keep

# 编译 Go 插件
# 插件支持任意语言：把对应产物放进 plugins/<name>/bin/ 并在 manifest 声明入口即可。
# 内嵌前 gzip 压缩（-k 保留源文件），二进制体积更小；安装时核心自动解压。
#
# 平台后缀：Windows 目标的插件入口必须是 .exe，否则核心 exec 时报
# 「executable file not found in %PATH%」——文件名没有 .exe 时 Windows 不会当可执行文件。
# 内嵌的 manifest 是拷贝件，这里同步改写它的 command 行，保证「manifest 声明什么、磁盘上就是什么」。
BINEXT=""
TARGET_OS="$(GOOS="${GOOS:-}" "$GO" env GOOS)"
if [ "$TARGET_OS" = "windows" ]; then
  BINEXT=".exe"
fi
for p in $PLUGINS; do
  [ -d "plugins/$p" ] || { echo "跳过不存在的插件: $p"; continue; }
  echo "[2/4] 编译并压缩插件: $p"
  mkdir -p "internal/embed/plugins/$p/bin"
  (cd "plugins/$p" && "$GO" build -trimpath -ldflags="-s -w" -o "../../internal/embed/plugins/$p/bin/$p$BINEXT" .)
  gzip -9 -k -f "internal/embed/plugins/$p/bin/$p$BINEXT"
  rm -f "internal/embed/plugins/$p/bin/$p$BINEXT"   # 只保留 .gz，核心安装时解压
  cp "plugins/$p/manifest.yaml" "internal/embed/plugins/$p/manifest.yaml"
  if [ -n "$BINEXT" ]; then
    # 只改「command: bin/<name>」这一行的后缀，保留行尾注释
    sed -i -E "s#^(command:[[:space:]]*bin/${p})([[:space:]]|\$)#\1${BINEXT}\2#" "internal/embed/plugins/$p/manifest.yaml"
  fi
done

# 编译面板核心
echo "[3/4] 编译面板核心…"
mkdir -p "$OUT"
"$GO" build -trimpath -ldflags="-s -w" -o "$OUT/panel" ./cmd/panel

echo "[4/4] 完成: $OUT/panel ($(du -h "$OUT/panel" | cut -f1))"
echo "      运行开发版: PANEL_HOME=/tmp/mp-dev LISTEN_ADDR=127.0.0.1:8787 $OUT/panel"
