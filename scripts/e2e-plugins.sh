#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# 六插件端到端冒烟脚本（bash 版：Linux / macOS / Git Bash）
#
# 做什么：编译面板核心 + 六个 Go 插件 → 在临时 PANEL_HOME 里按「拷贝即安装」摆好 →
#         起真实进程 → 用 etc/.env 里的一次性令牌走完初始化 → 登录 →
#         依次 curl 六个插件页面（/p/<name>/），全部断言 200 且是 HTML。
#
# 与 internal/e2e/e2e_test.go 的分工：e2e_test.go 更严格（还验「停掉后网关按需冷启动」
# 与 PID 变化），但要求 go test 环境；本脚本更简，服务器上 `bash scripts/e2e-plugins.sh`
# 就能跑完一轮，作为发版前的手工冒烟。
#
# 用法：bash scripts/e2e-plugins.sh
# 依赖：go、curl（缺一即明确报错退出）
# 说明：仅用于本地/CI 验收，不参与发布构建；临时目录在退出时一定删除（异常路径也一样）。

set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
[ -f "$REPO/go.mod" ] || { printf '找不到仓库根目录（%s 下没有 go.mod）\n' "$REPO" >&2; exit 1; }

PLUGINS=(hello file-manager resource-monitor terminal https-front mcp-agent)
USER_NAME=admin
USER_PASS=AdminPass123
PORT_START=18900
PORT_TRIES=80

if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
  C_OK=$'\033[32m'; C_ERR=$'\033[31m'; C_STEP=$'\033[33m'; C_DIM=$'\033[2m'; C_END=$'\033[0m'
else
  C_OK=''; C_ERR=''; C_STEP=''; C_DIM=''; C_END=''
fi

step() { printf '\n%s==> %s%s\n' "$C_STEP" "$*" "$C_END"; }
ok()   { printf '  %s✓%s %s\n' "$C_OK" "$C_END" "$*"; }
info() { printf '  %s%s%s\n' "$C_DIM" "$*" "$C_END"; }
die()  { printf '\n%s错误：%s%s\n' "$C_ERR" "$*" "$C_END" >&2; exit 1; }

command -v go   >/dev/null 2>&1 || die "找不到 go：请先把 Go 工具链放进 PATH（go version 应能输出）"
command -v curl >/dev/null 2>&1 || die "找不到 curl：本脚本用 curl 调用面板接口，请先安装 curl（Debian/Ubuntu: apt install curl；macOS 自带）"

# MSYS（Git Bash）把参数交给原生程序前会做一次路径转换，但转换规则对环境变量并不稳定；
# 这里显式换成 Windows 形式，避免 PANEL_HOME / go build -o 被解释成奇怪的位置。
native_path() {
  if command -v cygpath >/dev/null 2>&1; then cygpath -m "$1"; else printf '%s' "$1"; fi
}

WORK="$(mktemp -d "${TMPDIR:-/tmp}/iotae2e-XXXXXX")"
HOME_DIR="$WORK/home"
PANEL_LOG="$WORK/panel.log"
BASE=""
PANEL_PID=""
COOKIE=""
INSTALLED=()
N_INSTALLED=0

# 退出清理：无论成功、失败还是 Ctrl-C，都杀掉面板进程并删掉临时目录，
# 异常退出也不在机器上留垃圾（失败时先打印日志尾巴再删，排查信息不丢）。
on_exit() {
  local rc=$?
  trap - EXIT INT TERM
  set +e
  stop_panel
  if [ "$rc" -ne 0 ] && [ -f "$PANEL_LOG" ]; then
    printf '\n%s---- 面板日志尾部（最后 60 行）----%s\n' "$C_DIM" "$C_END"
    tail -n 60 "$PANEL_LOG"
  fi
  rm -rf "$WORK"
  exit "$rc"
}

# stop_panel 先请核心自己停插件，再杀核心：
# 核心被强杀时插件子进程会变成孤儿，继续占着 19000-19999 端口，下次跑就撞「插件启动超时」。
stop_panel() {
  [ -n "$PANEL_PID" ] || return 0
  if [ -n "$COOKIE" ]; then
    local p
    for p in ${INSTALLED[@]+"${INSTALLED[@]}"}; do
      curl -sS -m 5 -o /dev/null -b "$COOKIE" -X POST "$BASE/api/plugins/$p/stop" >/dev/null 2>&1 || true
    done
  fi
  case "$(uname -s)" in
    MINGW*|MSYS*|CYGWIN*)
      # Windows 上 kill 只结束核心自己，taskkill /T 才会连插件子进程一起收掉
      taskkill //F //T //PID "$PANEL_PID" >/dev/null 2>&1 || true ;;
  esac
  kill "$PANEL_PID" 2>/dev/null || true
  wait "$PANEL_PID" 2>/dev/null || true
  PANEL_PID=""
}

trap on_exit EXIT INT TERM

# ---------- 0. 环境探测 ----------
GOOS_VAL="$(go env GOOS)"
EXT=""
[ "$GOOS_VAL" = "windows" ] && EXT=".exe"
GOARCH_VAL="$(go env GOARCH)"
HOME_NATIVE="$(native_path "$HOME_DIR")"

printf '仓库: %s\n' "$REPO"
printf '平台: %s/%s（二进制后缀 "%s"）\n' "$GOOS_VAL" "$GOARCH_VAL" "$EXT"
printf '工作目录: %s\n' "$WORK"

mkdir -p "$HOME_DIR/bin" "$HOME_DIR/etc" "$HOME_DIR/data" "$HOME_DIR/logs" "$HOME_DIR/plugins"

# ---------- 1. 编译核心与插件 ----------
step "[1/5] 编译面板核心与插件"
( cd "$REPO" && go build -trimpath -o "$(native_path "$HOME_DIR/bin/panel$EXT")" ./cmd/panel ) \
  || die "面板核心编译失败"
ok "panel core"

for p in "${PLUGINS[@]}"; do
  src="$REPO/plugins/$p"
  if [ ! -d "$src" ]; then
    info "跳过不存在的插件目录: $p"
    continue
  fi
  dst="$HOME_DIR/plugins/$p"
  mkdir -p "$dst/bin"
  ( cd "$src" && go build -trimpath -o "$(native_path "$dst/bin/$p$EXT")" . ) \
    || die "插件 $p 编译失败"
  # manifest 的 command 写的是 bin/<name>；Windows 上产物带 .exe，
  # 核心用 os.Stat 校验入口路径，不改这一行就会报「插件入口不存在」。
  if [ -n "$EXT" ]; then
    sed -E "s#^(command:[[:space:]]*bin/[A-Za-z0-9._-]+)#\1$EXT#" "$src/manifest.yaml" >"$dst/manifest.yaml"
  else
    cp "$src/manifest.yaml" "$dst/manifest.yaml"
  fi
  INSTALLED+=("$p")
  N_INSTALLED=$((N_INSTALLED + 1))
  info "已安装 $p（拷贝即安装）"
done
[ "$N_INSTALLED" -gt 0 ] || die "没有任何插件被编译安装"

# ---------- 2. 起面板 ----------
step "[2/5] 启动面板核心"
# 从 18900 起探一个空闲端口：用 bash 内建 /dev/tcp 试连，连得上说明有人在听。
port_in_use() { ( exec 3<>"/dev/tcp/127.0.0.1/$1" ) >/dev/null 2>&1; }
PORT=""
for ((p = PORT_START; p < PORT_START + PORT_TRIES; p++)); do
  if ! port_in_use "$p"; then PORT="$p"; break; fi
done
[ -n "$PORT" ] || die "在 $PORT_START-$((PORT_START + PORT_TRIES)) 范围内找不到空闲端口"
BASE="http://127.0.0.1:$PORT"

PANEL_HOME="$HOME_NATIVE" LISTEN_ADDR="127.0.0.1:$PORT" "$HOME_DIR/bin/panel$EXT" >"$PANEL_LOG" 2>&1 &
PANEL_PID=$!

# 轮询 /api/setup/state 代替 sleep：机器慢一点就多等几轮，而不是写死等两秒。
ready=0
for _ in $(seq 1 150); do
  if curl -fsS -m 2 -o /dev/null "$BASE/api/setup/state" 2>/dev/null; then ready=1; break; fi
  kill -0 "$PANEL_PID" 2>/dev/null || die "面板进程在就绪前退出"
  sleep 0.1
done
[ "$ready" = 1 ] || die "面板在 15 秒内没有就绪（GET $BASE/api/setup/state 一直失败）"
ok "监听 $BASE（pid $PANEL_PID）"

# ---------- 3. 首次初始化（一次性令牌） ----------
step "[3/5] 首次初始化（令牌门禁）"
[ -f "$HOME_DIR/etc/.env" ] || die "面板没有生成 etc/.env"
TOKEN="$(sed -n 's/^PANEL_SETUP_TOKEN=//p' "$HOME_DIR/etc/.env" | tail -n 1 | tr -d '\r')"
[ -n "$TOKEN" ] || die "etc/.env 里没有 PANEL_SETUP_TOKEN：核心应为未初始化的面板生成一次性令牌"
ok "从 etc/.env 取到一次性令牌（长度 ${#TOKEN}）"

SETUP_JAR="$WORK/setup.jar"
res="$(curl -sS -m 10 -c "$SETUP_JAR" -b "$SETUP_JAR" -o "$WORK/verify.json" -w '%{http_code}' \
  -H 'Content-Type: application/json' --data-binary "{\"token\":\"$TOKEN\"}" "$BASE/api/setup/verify")" \
  || die "POST /api/setup/verify 请求失败"
[ "$res" = 200 ] || die "POST /api/setup/verify 期望 200，实际 $res：$(cat "$WORK/verify.json")"
grep -q 'mp_setup' "$SETUP_JAR" || die "令牌校验通过但没有签发向导通行证 cookie（mp_setup）"
ok "令牌通过，已取得向导通行证"

res="$(curl -sS -m 20 -c "$SETUP_JAR" -b "$SETUP_JAR" -o "$WORK/start.json" -w '%{http_code}' \
  -H 'Content-Type: application/json' \
  --data-binary "{\"username\":\"$USER_NAME\",\"password\":\"$USER_PASS\",\"plugins\":[]}" \
  "$BASE/api/setup/start")" || die "POST /api/setup/start 请求失败"
[ "$res" = 202 ] || die "POST /api/setup/start 期望 202，实际 $res：$(cat "$WORK/start.json")"

inited=0
for _ in $(seq 1 300); do
  res="$(curl -sS -m 10 -b "$SETUP_JAR" -o "$WORK/status.json" -w '%{http_code}' \
    "$BASE/api/setup/status")" || die "轮询 /api/setup/status 失败"
  case "$res" in
    200)
      if grep -q '"complete":true' "$WORK/status.json"; then inited=1; break; fi ;;
    400)
      # 建号成功的一瞬间，setupAuth 就以「面板已初始化」把 status 挡掉，
      # 所以这里可能先看到 400 而不是 complete=true（面板现有行为，前端进度条同理会卡住）。
      inited=1; break ;;
    *)
      die "轮询 /api/setup/status 得到意外状态 $res：$(cat "$WORK/status.json")" ;;
  esac
  sleep 0.05
done
[ "$inited" = 1 ] || die "初始化在 15 秒内没有完成"
ok "管理员 $USER_NAME 已创建"

LEFT="$(sed -n 's/^PANEL_SETUP_TOKEN=//p' "$HOME_DIR/etc/.env" | tail -n 1 | tr -d '\r')"
[ -z "$LEFT" ] || die "初始化完成后 etc/.env 里的一次性令牌没有被清空（现值 $LEFT）"
res="$(curl -sS -m 10 -o "$WORK/reuse.json" -w '%{http_code}' \
  -H 'Content-Type: application/json' --data-binary "{\"token\":\"$TOKEN\"}" "$BASE/api/setup/verify")" \
  || die "复用旧令牌的请求失败"
[ "$res" = 400 ] || die "初始化完成后旧令牌仍然可用（期望 400，实际 $res）"
ok "令牌用毕即焚（.env 已清空，旧令牌复用被拒）"

# ---------- 4. 登录 + 逐插件 curl ----------
step "[4/5] 登录并逐插件请求页面"
COOKIE="$WORK/web.jar"
res="$(curl -sS -m 30 -c "$COOKIE" -b "$COOKIE" -o "$WORK/login.json" -w '%{http_code}' \
  -H 'Content-Type: application/json' \
  --data-binary "{\"username\":\"$USER_NAME\",\"password\":\"$USER_PASS\"}" "$BASE/api/login")" \
  || die "POST /api/login 请求失败"
[ "$res" = 200 ] || die "登录失败（期望 200，实际 $res）：$(cat "$WORK/login.json")"
ok "登录成功"

ROWS=()   # 结算表格：插件 / HTTP 码 / 耗时 / 类型
failed=0
for p in ${INSTALLED[@]+"${INSTALLED[@]}"}; do
  line="$(curl -sS -m 60 -b "$COOKIE" -o "$WORK/page-$p.html" -w '%{http_code}|%{time_total}|%{content_type}' \
    "$BASE/p/$p/")" || die "GET /p/$p/ 请求失败"
  IFS='|' read -r code elapsed ctype <<<"$line"
  ms="$(awk -v t="$elapsed" 'BEGIN { printf "%.0f", t * 1000 }')"
  ROWS+=("$(printf '%-16s %-6s %8s ms  %s' "$p" "$code" "$ms" "$ctype")")
  if [ "$code" != 200 ]; then
    printf '  %s✗%s %s → HTTP %s（响应体 %s 字节）\n' \
      "$C_ERR" "$C_END" "$p" "$code" "$(wc -c <"$WORK/page-$p.html" | tr -d ' ')"
    failed=1
    continue
  fi
  case "$ctype" in
    text/html*) info "$p → 200 text/html（${ms} ms）" ;;
    *)
      printf '  %s✗%s %s → 200 但 Content-Type 不是 HTML：%s\n' "$C_ERR" "$C_END" "$p" "$ctype"
      failed=1 ;;
  esac
done

# ---------- 5. 收尾 ----------
step "[5/5] 收尾"
stop_panel
ok "面板进程已停止"

if [ "$failed" -ne 0 ]; then
  printf '\n%s有插件页面未能正常打开%s\n' "$C_ERR" "$C_END" >&2
  exit 1
fi

printf '\n%s===== 插件验收结果 =====%s\n' "$C_STEP" "$C_END"
# 表头宽度按「中文占两个显示列」调过：%-14s 的"插件"正好对齐 %-16s 的插件名
printf '%-14s %-6s %6s ms  %s\n' "插件" "HTTP" "耗时" "类型"
for row in ${ROWS[@]+"${ROWS[@]}"}; do printf '%s\n' "$row"; done
printf '\n%s全部 %d 个插件：页面 200、类型 HTML%s\n' "$C_OK" "$N_INSTALLED" "$C_END"
