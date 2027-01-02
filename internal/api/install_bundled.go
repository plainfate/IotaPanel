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

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"iotapanel/internal/db"
	"iotapanel/internal/embed"
	"iotapanel/internal/plugins"
)

// bundledInstallResult 描述一次内嵌插件安装/更新的结果（供插件中心接口返回）。
type bundledInstallResult struct {
	Updated   bool   `json:"updated"`
	Restarted bool   `json:"restarted"`
	Version   string `json:"version"`
}

// installBundled 安装或更新内嵌官方插件（复制文件 + 登记数据库，无需重启面板）。
//
// 更新语义：
//   - 运行中的插件先停后装再起：Windows 上正在运行的 exe 会被锁住，不停会直接
//     「备份旧版本失败」；而且即使能覆盖，旧进程用的仍是旧二进制，界面显示已更新、
//     实际跑的还是老代码。
//   - 保留安装时间与「后台保活」设置（新 manifest 未声明 keepalive 也不清掉用户选择）。
//   - 安装失败时尽量把旧版本重新拉起来，避免一次失败的更新让插件直接不可用。
func (s *Server) installBundled(name string) (bundledInstallResult, error) {
	var res bundledInstallResult
	// 冷启动进行中不要替换目录：旧进程可能刚拉起、runtimes 里还没有它，
	// 此时装完会被当成「未运行」而不重启，用户以为更新了、实际跑的还是旧二进制。
	// 用 manager 的启动完成信号等待（最多 10 秒），且不在 installMu 内等待，
	// 避免一个慢插件把其他安装/更新一起堵住。
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.mgr.WaitStarting(waitCtx, name); err != nil {
		return res, fmt.Errorf("插件 %s 正在启动，请稍后重试", name)
	}
	s.installMu.Lock()
	defer s.installMu.Unlock()
	// 等待期间可能有另一个安装流程重新触发了启动；拿到锁后再确认一次。
	if s.mgr.IsStarting(name) {
		return res, fmt.Errorf("插件 %s 正在启动，请稍后重试", name)
	}
	existing, installed := s.db.GetPlugin(name)
	wasRunning := s.mgr.Status(name).Running
	if wasRunning {
		if err := s.mgr.Stop(name); err != nil {
			// 状态检查与 Stop 之间插件可能刚好空闲退出/崩溃：此时 Stop 会报
			// 「插件未在运行」。再确认一次状态，确实已经不在运行就继续安装，
			// 不要因为一次无害的竞态让更新失败。
			if s.mgr.Status(name).Running {
				return res, fmt.Errorf("停止运行中的插件失败: %w", err)
			}
			wasRunning = false
		}
	}
	restore := func() {
		if wasRunning {
			if _, err := s.mgr.Start(name); err != nil {
				s.log.Warn("更新失败后恢复旧插件失败", "plugin", name, "err", err)
			}
		}
	}
	if err := plugins.InstallFromEmbed(embed.Plugins, s.cfg.Home, name); err != nil {
		restore()
		return res, err
	}
	mf, err := plugins.LoadManifest(filepath.Join(s.cfg.Home, "plugins", name))
	if err != nil {
		restore()
		return res, err
	}
	installedAt := time.Now().Format(time.RFC3339)
	if installed && existing.InstalledAt != "" {
		installedAt = existing.InstalledAt
	}
	keepalive := mf.Keepalive || (installed && existing.Keepalive)
	if err := s.db.UpsertPlugin(db.PluginRecord{
		Name: mf.Name, Title: mf.Title, Version: mf.Version,
		Author: mf.Author, Description: mf.Description,
		Keepalive: keepalive, InstalledAt: installedAt, Source: "bundled",
	}); err != nil {
		restore()
		return res, err
	}
	res.Updated = installed
	res.Version = mf.Version
	if wasRunning {
		if _, err := s.mgr.Start(name); err != nil {
			s.log.Warn("更新后重启插件失败（新版本已安装，可手动启动）", "plugin", name, "err", err)
		} else {
			res.Restarted = true
		}
	}
	s.log.Info("plugin installed", "plugin", name, "version", mf.Version, "updated", res.Updated)
	return res, nil
}
