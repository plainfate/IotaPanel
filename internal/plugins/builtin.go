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

// 内置插件注册表（0.4.0-beta.1 单进程多插件模式）。
//
// 官方插件全部以 Go 包形式链接进面板二进制，由面板进程内的 net/http 服务器
// 直接承载——不再为每个插件 fork 一个子进程。所有内置插件共享同一个进程
// （一个 panel 进程 = 核心 + 全部插件），端口仍按插件独立分配，网关与外部
// 行为保持不变。
package plugins

import (
	"net/http"

	cron "iotapanel/plugins/cron"
	database "iotapanel/plugins/database"
	docker "iotapanel/plugins/docker"
	filemanager "iotapanel/plugins/file-manager"
	firewall "iotapanel/plugins/firewall"
	hello "iotapanel/plugins/hello"
	httpsfront "iotapanel/plugins/https-front"
	mcpagent "iotapanel/plugins/mcp-agent"
	resourcemonitor "iotapanel/plugins/resource-monitor"
	terminal "iotapanel/plugins/terminal"
)

type builtinDef struct {
	handler func() http.Handler
	stop    func()
}

var builtinPlugins = map[string]builtinDef{
	"hello":            {handler: hello.Handler},
	"cron":             {handler: cron.Handler},
	"database":         {handler: database.Handler},
	"docker":           {handler: docker.Handler},
	"file-manager":     {handler: filemanager.Handler},
	"firewall":         {handler: firewall.Handler},
	"https-front":      {handler: httpsfront.Handler, stop: httpsfront.Stop},
	"mcp-agent":        {handler: mcpagent.Handler},
	"resource-monitor": {handler: resourcemonitor.Handler},
	"terminal":         {handler: terminal.Handler},
}

// IsBuiltin 报告插件是否内置（流程内承载，不启动子进程）。
func IsBuiltin(name string) bool {
	_, ok := builtinPlugins[name]
	return ok
}
