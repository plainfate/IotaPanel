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

package api

// 系统操作：重启面板、查看核心日志。

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"

	"iotapanel/internal/plugins"
)

// handleSystemRestart 触发面板重启（异步）：
//   - systemd 安装：systemctl restart iotapanel
//   - 非 systemd：调用自身 CLI restart（停止旧进程 + 分离式重拉）
func (s *Server) handleSystemRestart(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "msg": "重启已触发，约 2 秒后恢复，请稍后刷新页面"})
	// 先把响应真正写出去，再启动重启子进程；不靠固定 sleep 猜“应该发完了”。
	if err := http.NewResponseController(w).Flush(); err != nil {
		s.log.Warn("刷新重启响应失败", "err", err)
	}
	go func() {
		exe, err := os.Executable()
		if err != nil {
			s.log.Error("重启失败：无法定位自身二进制", "err", err)
			return
		}
		cmd := exec.Command(exe, "restart")
		if err := cmd.Start(); err != nil {
			s.log.Error("重启失败：无法拉起 restart 子进程", "err", err)
			return
		}
		// 必须回收子进程：否则它会以僵尸状态挂在面板进程下，直到面板退出才被 init 接管
		if err := cmd.Wait(); err != nil {
			s.log.Warn("restart 子进程退出异常", "err", err)
		}
	}()
}

// handleLog 返回核心日志 logs/panel.log 的最后 150 行。
// 与插件日志共用尾部读取实现：整文件读入内存在日志涨到 GB 级时会把面板打爆。
func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	path := filepath.Join(s.cfg.Home, "logs", "panel.log")
	tail, err := plugins.TailFile(path, 150, 512<<10)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]string{"log": ""})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"log": tail})
}
