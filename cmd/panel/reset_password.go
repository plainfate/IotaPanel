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

// `panel reset-password`：忘记管理员密码时的本地自救命令。
//
// 安全与一致性约定：
//   - 只在面板核心完全退出后修改 data/panel.json，避免与运行中核心双写覆盖；
//   - 原本未运行的面板改完库后保持停止，绝不顺手拉起；
//   - 新密码由 crypto/rand 生成，只哈希入库，明文仅在成功收尾时向终端打印一次（不写日志文件）。

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"strings"
	"time"

	"iotapanel/internal/auth"
	"iotapanel/internal/db"
)

const (
	resetPasswordLength = 20
	// 去掉易混淆字符（0/O/o、1/I/l）后的字母数字集合。
	resetPasswordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnpqrstuvwxyz23456789"
)

// generateRandomPassword 用 crypto/rand 生成指定长度的强随机密码。
func generateRandomPassword(n int) (string, error) {
	max := big.NewInt(int64(len(resetPasswordAlphabet)))
	out := make([]byte, n)
	for i := range out {
		idx, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = resetPasswordAlphabet[idx.Int64()]
	}
	return string(out), nil
}

// resetAdminPassword 打开 home 下的数据库完成密码重置并关闭落盘。
func resetAdminPassword(home string) (username, newPassword string, err error) {
	database, err := db.Open(home)
	if err != nil {
		return "", "", fmt.Errorf("打开数据库失败: %w", err)
	}
	username, newPassword, err = resetAdminPasswordInDB(database)
	if cerr := database.Close(); err == nil && cerr != nil {
		err = fmt.Errorf("保存数据库失败: %w", cerr)
	}
	return username, newPassword, err
}

// resetAdminPasswordInDB 在已打开的数据库上执行核心修改：
// 重置主管理员密码并吊销其全部会话（含 API 会话）。
func resetAdminPasswordInDB(database *db.DB) (username, newPassword string, err error) {
	user, err := database.PrimaryUser()
	if err != nil {
		if errors.Is(err, db.ErrNoPrimaryUser) {
			return "", "", errors.New("面板尚未初始化（数据库中不存在管理员账号）")
		}
		return "", "", err
	}
	pw, err := generateRandomPassword(resetPasswordLength)
	if err != nil {
		return "", "", fmt.Errorf("生成随机密码失败: %w", err)
	}
	salt, hashHex, err := auth.HashPassword(pw)
	if err != nil {
		return "", "", fmt.Errorf("生成密码哈希失败: %w", err)
	}
	// 注意签名顺序：UpdatePassword(username, hash, salt)
	if err := database.UpdatePassword(user.Username, hashHex, salt); err != nil {
		return "", "", fmt.Errorf("更新管理员密码失败: %w", err)
	}
	if err := database.RevokeAllSessions(user.Username); err != nil {
		return "", "", fmt.Errorf("吊销历史会话失败: %w", err)
	}
	return user.Username, pw, nil
}

// resetPasswordDeps 封装进程与 systemd 副作用，单测注入替身以避免真实启停。
type resetPasswordDeps struct {
	hasSystemd    func() bool
	systemdActive func() bool
	findPIDs      func() []int
	runSystemctl  func(action string) error
	cliStop       func()
	cliStart      func()
	waitExit      func(timeout time.Duration) bool
	resetDB       func(home string) (string, string, error)
}

// cliResetPassword 执行 `panel reset-password` 子命令，失败时以非 0 退出码结束。
func cliResetPassword() {
	home := resolveHome()
	if home != "" {
		// 固定 PANEL_HOME，确保非 systemd 恢复启动沿用同一安装目录。
		if err := os.Setenv("PANEL_HOME", home); err != nil {
			fmt.Fprintln(os.Stderr, "设置 PANEL_HOME 失败:", err)
			os.Exit(1)
		}
	}
	deps := resetPasswordDeps{
		hasSystemd: hasSystemd,
		systemdActive: func() bool {
			out, err := exec.Command("systemctl", "is-active", serviceName).Output()
			return err == nil && strings.TrimSpace(string(out)) == "active"
		},
		findPIDs:     findPanelPIDs,
		runSystemctl: runSystemctl,
		cliStop:      cliStop,
		cliStart:     cliStart,
		waitExit:     waitForPanelExit,
		resetDB:      resetAdminPassword,
	}
	if code := runResetPassword(home, os.Stdout, deps); code != 0 {
		os.Exit(code)
	}
}

// runResetPassword 执行「按需停服 → 改库 → 恢复原运行状态 → 打印一次性凭据」流程，返回退出码。
func runResetPassword(home string, out io.Writer, deps resetPasswordDeps) int {
	if strings.TrimSpace(home) == "" {
		fmt.Fprintln(out, "❌ 无法确定安装目录（resolveHome 为空），请设置 PANEL_HOME 后重试")
		return 1
	}

	useSystemd := deps.hasSystemd()
	wasRunning := len(deps.findPIDs()) > 0
	if useSystemd && deps.systemdActive() {
		wasRunning = true
	}

	startPanel := func() error {
		if useSystemd {
			return deps.runSystemctl("start")
		}
		deps.cliStart()
		return nil
	}

	// 原本在运行，或此刻仍检测到面板进程时，必须先停止并等进程完全消失。
	if wasRunning || len(deps.findPIDs()) > 0 {
		if useSystemd {
			if err := deps.runSystemctl("stop"); err != nil {
				fmt.Fprintf(out, "❌ 停止面板失败，已中止重置（数据库未修改）: %v\n", err)
				return 1
			}
		} else {
			deps.cliStop()
		}
		if !deps.waitExit(panelExitTimeout) || len(deps.findPIDs()) > 0 {
			fmt.Fprintln(out, "❌ 等待面板进程退出超时，已中止重置（数据库未修改，请检查残留进程）")
			return 1
		}
	}

	username, password, err := deps.resetDB(home)
	if err != nil {
		fmt.Fprintf(out, "❌ 重置密码失败: %v\n", err)
		if wasRunning {
			if serr := startPanel(); serr != nil {
				fmt.Fprintf(out, "⚠️ 恢复原面板运行也失败，请手动执行 panel start: %v\n", serr)
			} else {
				fmt.Fprintln(out, "已重新启动面板服务（本次密码重置未成功）。")
			}
		}
		return 1
	}

	if wasRunning {
		if err := startPanel(); err != nil {
			// 密码已经改入库，即便恢复启动失败也必须把新密码交给管理员，并返回非 0 提示手动拉起。
			fmt.Fprintf(out, "⚠️ 密码已重置，但面板重新启动失败，请手动执行 panel start: %v\n", err)
			fmt.Fprintf(out, "管理员账号: %s\n新密码: %s\n", username, password)
			return 1
		}
		fmt.Fprintln(out, "✅ 密码已重置，面板已恢复运行")
	} else {
		fmt.Fprintln(out, "✅ 密码已重置（面板原本未运行，保持停止状态）")
	}
	fmt.Fprintf(out, "管理员账号: %s\n新密码: %s\n", username, password)
	fmt.Fprintln(out, "请使用上述新密码登录，登录后请尽快在设置中修改密码。新密码仅显示这一次，且所有旧会话已强制下线。")
	return 0
}
