#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 plainfate <https://github.com/plainfate>
# ============================================================
# IotaPanel 发布打包脚本（多平台）
#
# 用法:
#   ./package.sh                              # 打包全部平台: linux-amd64 linux-arm64 windows-amd64 windows-arm64 darwin-amd64 darwin-arm64
#   ./package.sh --targets linux-amd64,linux-arm64   # 只打指定平台
#   ./package.sh --version 0.3.0              # 自定义版本号
#
# 产物（dist/）:
#   iotapanel-<版本>-linux-<amd64|arm64>.tar.gz        # 含 install.sh（一键安装）
#   iotapanel-<版本>-windows-amd64.tar.gz             # 纯二进制 + 说明
#   iotapanel-<版本>-darwin-amd64.tar.gz              # 纯二进制 + 说明
#   iotapanel-<版本>-windows-arm64.tar.gz             # 纯二进制 + 说明
#   iotapanel-<版本>-darwin-arm64.tar.gz              # 纯二进制 + 说明
#   各平台附带 .sha256 校验文件
#
# 说明: 各平台内嵌插件不同（依赖 unix 系统调用的插件不参与 Windows 构建）
# ============================================================
set -euo pipefail
cd "$(dirname "$0")"

VERSION=""
TARGETS=""

usage() {
  echo "用法: ./package.sh [--targets linux-amd64,linux-arm64,windows-amd64,windows-arm64,darwin-amd64,darwin-arm64] [--version 0.3.0]"
}

# 解析命令行参数
while [ $# -gt 0 ]; do
  case "$1" in
    --targets) TARGETS="$2"; shift 2 ;;
    --version) VERSION="$2"; shift 2 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "未知参数: $1"; usage; exit 1 ;;
  esac
done

# 版本号：优先 --version，否则从 config.go 读取
if [ -z "$VERSION" ]; then
  VERSION=$(grep -o 'Version = "[^"]*"' internal/config/config.go | head -1 | grep -o '"[^"]*"' | tr -d '"' || true)
fi
[ -z "$VERSION" ] && VERSION="0.3.0"

# 默认目标（全部平台；本机架构由 go env 判断，见文件末尾）
if [ -z "$TARGETS" ]; then
  TARGETS="linux-amd64,linux-arm64,windows-amd64,windows-arm64,darwin-amd64,darwin-arm64"
fi

export PATH=$PATH:/usr/local/go/bin
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"
mkdir -p dist

# 打包前自检：shell 脚本必须是 LF。
# 为什么必须卡这一步：发布包里的 install.sh 会被 Linux 当脚本执行，
# 一旦带 CRLF，Bash 会报 `set: pipefail: invalid option name` 直接跑不起来，
# 而 .gitattributes 只约束 git 内部的换行，管不到「工作区里已有的 CRLF 文件被原样 copy 进包」。
for f in install.sh build.sh package.sh; do
  if [ -f "$f" ] && grep -qU $'\r' "$f" 2>/dev/null; then
    echo "错误: $f 含 CRLF 行尾，发布包里它将无法在 Linux 执行。" >&2
    echo "      修复: sed -i 's/\r$//' $f   或   dos2unix $f" >&2
    exit 1
  fi
done

# 每个平台的内嵌插件列表。
# 判定依据是「这个插件在该平台能不能编译、编出来有没有意义」：
#   - terminal 依赖伪终端（creack/pty），Windows 没有 PTY，装进去只会得到一张「请改用 SSH」的页面
#   - file-manager / resource-monitor / https-front / mcp-agent 三平台均可编译，且各自做了平台分支
#   - firewall / database / docker 是 M3 的 Linux 专用插件：三者都能三平台编译，
#     但它们管的是 iptables/nft、mysql 客户端、docker CLI——Windows/macOS 上装了也只能显示
#     「当前平台不支持」，所以只进 linux 行（docs/M3-design.md §1.1 的约定）。
plugin_list() {
  case "$1" in
    linux-*)   echo "file-manager resource-monitor hello terminal https-front mcp-agent cron firewall database docker" ;;
    darwin-*)  echo "file-manager resource-monitor hello terminal https-front mcp-agent cron" ;;
    windows-*) echo "file-manager resource-monitor hello https-front mcp-agent cron" ;;
    *)         echo "file-manager resource-monitor hello" ;;
  esac
}

pack_platform() {
  local os_arch="$1"
  local os="${os_arch%-*}"
  local arch="${os_arch#*-}"
  local plugins
  plugins="$(plugin_list "$os_arch")"

  echo ""
  echo "========== 构建 ${os}/${arch} (插件: ${plugins// /, }) =========="
  if ! GOOS="$os" GOARCH="$arch" PLUGINS="$plugins" ./build.sh > "/tmp/mp-build-$os_arch.log" 2>&1; then
    echo "编译失败，日志如下："; tail -20 "/tmp/mp-build-$os_arch.log"; exit 1
  fi

  local NAME="iotapanel-${VERSION}-${os}-${arch}"
  local PKG="dist/$NAME"
  rm -rf "$PKG"
  mkdir -p "$PKG/bin"
  local BINNAME="panel"
  [ "$os" = "windows" ] && BINNAME="panel.exe"
  cp "bin/panel" "$PKG/bin/$BINNAME"
  chmod +x "$PKG/bin/$BINNAME"
  cp README.md LICENSE "$PKG/"

  if [ "$os" = "linux" ]; then
    cp install.sh "$PKG/"
    chmod +x "$PKG/install.sh"
  else
    # 非 Linux 平台附上使用说明
    cat > "$PKG/README.$os.md" <<EOF
# IotaPanel ${VERSION} (${os}/${arch})

非 Linux 平台的简化版：核心功能完整（认证、网关、插件进程管理），
但仅内置兼容本平台的插件（${plugins// /、}）。

启动: $PKG/bin/$BINNAME
（默认监听 :8787，PANEL_HOME 可自定义；首次访问走 Web 初始化向导）
EOF
  fi

  tar -C dist -czf "dist/$NAME.tar.gz" "$NAME"
  # 校验文件用相对文件名（不带 dist/ 前缀），用户下载到任意目录即可 sha256sum -c
  (cd dist && sha256sum "$NAME.tar.gz" > "$NAME.tar.gz.sha256")
  echo "    完成: dist/$NAME.tar.gz ($(du -h "dist/$NAME.tar.gz" | cut -f1))"
  echo "    校验: $(awk '{print $1}' "dist/$NAME.tar.gz.sha256")"
}

# 逐个平台打包
for t in ${TARGETS//,/ }; do
  pack_platform "$t"
done

# 恢复本机平台的 bin/panel（避免交叉编译产物留在本地无法运行）
# 用 go env 而不是 uname：uname 只反映内核，在 Windows(Git Bash)/macOS 上会把
# 「本机」错判成 linux，最后在 bin/ 里留下一个跑不起来的二进制。
echo ""
HOST_OS="$(go env GOOS)"
HOST_ARCH="$(go env GOARCH)"
echo "==> 恢复本机平台 ($HOST_OS/$HOST_ARCH) 的 bin/panel …"
# 本机重建用全量列表（与 build.sh 的默认值一致），否则在 Linux 上打完包后，
# bin/panel 反而比 dist/ 里的发布版少了 firewall/database/docker 三个插件。
GOOS="$HOST_OS" GOARCH="$HOST_ARCH" PLUGINS="file-manager resource-monitor hello terminal https-front mcp-agent cron firewall database docker" ./build.sh > /tmp/mp-build-native.log 2>&1 || {
  echo "    警告: 本机平台构建失败，日志见 /tmp/mp-build-native.log" >&2
  tail -5 /tmp/mp-build-native.log >&2 || true
}

echo ""
echo "✅ 打包完成，产物位于 dist/"
