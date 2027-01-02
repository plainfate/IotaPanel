// SPDX-License-Identifier: Apache-2.0
//
// Copyright (C) 2026 plainfate <https://github.com/plainfate>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

// MCP 工具注册表：工具定义、权限要求和实现放在同一处。
// 新增工具只需在 mcpTools 里加一项，tools/list 与 tools/call 自动同步。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// toolPermission 描述调用工具前必须满足的开关。
type toolPermission uint8

const (
	permRead  toolPermission = iota // 只读工具，受 enable_read 控制
	permWrite                       // 写操作，受 enable_write 控制
	permShell                       // 执行 shell，受 allow_shell 控制（高危，默认关）
)

// toolSpec 是单个 MCP 工具的定义与实现。
type toolSpec struct {
	name        string
	description string
	inputSchema map[string]any
	permission  toolPermission
	run         func(args map[string]any, home string, cfg Config, pc *panelClient) (string, error)
}

// objectSchema 构造无额外约束的 JSON Schema 对象。
func objectSchema(props map[string]any) map[string]any {
	if props == nil {
		props = map[string]any{}
	}
	return map[string]any{"type": "object", "properties": props}
}

// mcpTools 是 MCP 工具的唯一注册表，顺序即 tools/list 的返回顺序。
var mcpTools = []toolSpec{
	{
		name:        "get_status",
		description: "面板总体状态：管理员、插件数、运行中插件、监听配置",
		inputSchema: objectSchema(nil),
		permission:  permRead,
		run:         toolGetStatus,
	},
	{
		name:        "list_plugins",
		description: "列出已安装插件（名称/标题/版本/是否运行）",
		inputSchema: objectSchema(nil),
		permission:  permRead,
		run:         toolListPlugins,
	},
	{
		name:        "get_logs",
		description: "读取面板核心日志末尾（lines 默认 80）",
		inputSchema: objectSchema(map[string]any{"lines": map[string]any{"type": "number"}}),
		permission:  permRead,
		run:         toolGetLogs,
	},
	{
		name:        "get_metrics",
		description: "系统资源：CPU 负载、内存、磁盘、进程数",
		inputSchema: objectSchema(nil),
		permission:  permRead,
		run:         toolGetMetrics,
	},
	{
		name:        "plugin_action",
		description: "控制插件进程：action=start|stop|restart|keepalive，keepalive 需 enabled 布尔",
		inputSchema: objectSchema(map[string]any{
			"plugin":  map[string]any{"type": "string"},
			"action":  map[string]any{"type": "string", "enum": []string{"start", "stop", "restart", "keepalive"}},
			"enabled": map[string]any{"type": "boolean"},
		}),
		permission: permWrite,
		run:        toolPluginAction,
	},
	{
		name:        "run_command",
		description: "执行 shell 命令（需 config.yaml 设 allow_shell: true；高危）",
		inputSchema: objectSchema(map[string]any{"command": map[string]any{"type": "string"}}),
		permission:  permShell,
		run:         toolRunCommand,
	},
}

// toolDefs 从注册表生成 MCP tools/list 的返回内容。
func toolDefs() []map[string]any {
	defs := make([]map[string]any, 0, len(mcpTools))
	for _, t := range mcpTools {
		defs = append(defs, map[string]any{
			"name":        t.name,
			"description": t.description,
			"inputSchema": t.inputSchema,
		})
	}
	return defs
}

// callTool 查注册表、做权限检查后调用对应实现。
func callTool(name string, args map[string]any, home string, cfg Config, pc *panelClient) (string, error) {
	for _, t := range mcpTools {
		if t.name != name {
			continue
		}
		switch t.permission {
		case permRead:
			if !cfg.EnableRead {
				return "", fmt.Errorf("只读工具已关闭（可在配置页开启）")
			}
		case permWrite:
			if !cfg.EnableWrite {
				return "", fmt.Errorf("写操作已关闭（可在配置页开启）")
			}
		case permShell:
			if !cfg.AllowShell {
				return "", fmt.Errorf("run_command 未启用：config.yaml 设 allow_shell: true（高危操作请谨慎）")
			}
		}
		return t.run(args, home, cfg, pc)
	}
	return "", fmt.Errorf("未知工具: %s", name)
}

// toolGetStatus 汇总面板数据。面板数据文件属于内部实现细节，这里只做
// 「尽力读取 + 明确告警」：解析失败时绝不能静默返回 0，否则运维会把
// 「文件损坏」误判成「没有用户/插件」。
func toolGetStatus(_ map[string]any, home string, _ Config, _ *panelClient) (string, error) {
	var warns []string
	users, plugins, err := countPanelData(filepath.Join(home, "data", "panel.json"))
	if err != nil {
		// 包装后的 os 错误里带着绝对路径，落进 warns 就会被回给 MCP 客户端
		warns = append(warns, "panel.json: "+trimHomePath(home, err.Error()))
	}
	running, err := countRunning(filepath.Join(home, "etc", "port-map.json"))
	if err != nil {
		warns = append(warns, "port-map.json: "+trimHomePath(home, err.Error()))
	}
	env := readEnv(filepath.Join(home, "etc", ".env"))
	out := fmt.Sprintf("panel_home=%s\nlisten_addr=%s\nadmin_created=%v\nplugins_installed=%d\nplugins_running=%d\ntrust_proxy=%s",
		home, env["LISTEN_ADDR"], users > 0, plugins, running, env["PANEL_TRUST_PROXY"])
	if len(warns) > 0 {
		out += "\n\n[warn] 以下数据读取失败，上面的计数可能为 0 或偏小：\n- " + strings.Join(warns, "\n- ")
	}
	return out, nil
}

// toolListPlugins 列出已安装插件及运行状态。
func toolListPlugins(_ map[string]any, home string, _ Config, _ *panelClient) (string, error) {
	entries, err := os.ReadDir(filepath.Join(home, "plugins"))
	if err != nil {
		return "", fmt.Errorf("读取插件目录失败: %s", trimHomePath(home, err.Error()))
	}
	pm, pmErr := readPortMap(filepath.Join(home, "etc", "port-map.json"))
	var out []string
	var warns []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		mf := Manifest{}
		if b, err := os.ReadFile(filepath.Join(home, "plugins", e.Name(), "manifest.yaml")); err == nil {
			if err := yaml.Unmarshal(b, &mf); err != nil {
				warns = append(warns, fmt.Sprintf("# 警告: %s 的 manifest.yaml 解析失败: %v", e.Name(), err))
			}
		}
		_, running := pm[e.Name()]
		out = append(out, fmt.Sprintf("- %s (%s v%s) running=%v", e.Name(), mf.Title, mf.Version, running))
	}
	sort.Strings(out)
	if pmErr != nil {
		// running 全部是 false 时最容易被误读成「插件都没跑」，必须点明原因
		warns = append(warns, "# 警告: port-map.json 读取失败（"+trimHomePath(home, pmErr.Error())+"），下面的 running 状态不可信")
	}
	if len(warns) > 0 {
		out = append(warns, out...)
	}
	return strings.Join(out, "\n"), nil
}

// toolGetLogs 读取核心日志末尾，lines 默认 80。
func toolGetLogs(args map[string]any, home string, _ Config, _ *panelClient) (string, error) {
	lines := 80
	if n, ok := args["lines"].(float64); ok && n > 0 {
		lines = int(n)
	}
	return readLogTail(filepath.Join(home, "logs", "panel.log"), lines)
}

// toolGetMetrics 返回系统资源摘要。采集脚本按平台区分：Unix 的
// uptime/free/df 在 Windows 上不存在，用 cmd 跑只会拿到一堆
// "不是内部或外部命令"。
func toolGetMetrics(_ map[string]any, _ string, _ Config, _ *panelClient) (string, error) {
	text, err := runMetrics()
	if err != nil {
		return text, err
	}
	return text, nil
}

// toolPluginAction 通过面板 API 控制插件进程。
func toolPluginAction(args map[string]any, home string, cfg Config, pc *panelClient) (string, error) {
	if cfg.AdminPassword == "" {
		return "", fmt.Errorf("写操作未启用：请先在 %s 填写 admin_password", trimHomePath(home, filepath.Join(home, "etc", "mcp-agent", "config.yaml")))
	}
	plugin, _ := args["plugin"].(string)
	action, _ := args["action"].(string)
	if plugin == "" {
		return "", fmt.Errorf("缺少 plugin")
	}
	var body string
	switch action {
	case "start", "stop", "restart":
	case "keepalive":
		enabled, _ := args["enabled"].(bool)
		b, _ := json.Marshal(map[string]any{"enabled": enabled})
		body = string(b)
	default:
		return "", fmt.Errorf("action 需为 start/stop/restart/keepalive")
	}
	code, b, err := pc.api("POST", "/api/plugins/"+url.PathEscape(plugin)+"/"+action, body)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("面板返回 HTTP %d: %s", code, strings.TrimSpace(string(b)))
	}
	return strings.TrimSpace(string(b)), nil
}

// toolRunCommand 执行 shell 命令；allow_shell 开关由注册表的权限检查负责。
func toolRunCommand(args map[string]any, _ string, _ Config, _ *panelClient) (string, error) {
	cmd, _ := args["command"].(string)
	if cmd == "" {
		return "", fmt.Errorf("缺少 command")
	}
	text, err := runShell(cmd)
	if err != nil {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += fmt.Sprintf("[exit %v]", err)
	}
	return text, nil
}
