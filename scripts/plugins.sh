#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Copyright (C) 2026 plainfate <https://github.com/plainfate>
#
# 官方插件清单的唯一数据源：build.sh 与 package.sh 都从这里取。
# 新增官方插件时只改这里；平台差异也在这里维护。

ALL_PLUGINS="file-manager resource-monitor hello terminal https-front mcp-agent cron firewall database docker"

# 按目标平台返回内嵌插件列表（参数形如 linux-amd64 / darwin-arm64 / windows-amd64）。
plugin_list() {
  case "$1" in
    linux-*)   echo "$ALL_PLUGINS" ;;
    darwin-*)  echo "file-manager resource-monitor hello terminal https-front mcp-agent cron" ;;
    windows-*) echo "file-manager resource-monitor hello https-front mcp-agent cron" ;;
    *)         echo "file-manager resource-monitor hello" ;;
  esac
}
