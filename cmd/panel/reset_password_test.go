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

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"iotapanel/internal/auth"
	"iotapanel/internal/db"
)

// setupPanelDBWithAdmin 在临时目录建库、写入管理员与两类会话，供重置密码测试使用。
func setupPanelDBWithAdmin(t *testing.T, oldPassword string) (home, username string) {
	t.Helper()
	home = t.TempDir()
	database, err := db.Open(home)
	if err != nil {
		t.Fatalf("打开临时数据库失败: %v", err)
	}
	salt, hashHex, err := auth.HashPassword(oldPassword)
	if err != nil {
		t.Fatalf("生成旧密码哈希失败: %v", err)
	}
	username = "admin"
	if err := database.CreateUser(db.User{Username: username, Salt: salt, PasswordHash: hashHex}); err != nil {
		t.Fatalf("创建管理员失败: %v", err)
	}
	expires := time.Now().Add(time.Hour).Format(time.RFC3339)
	for i, isAPI := range []bool{false, true} {
		err := database.CreateSession(db.Session{
			TokenHash: fmt.Sprintf("token-hash-%d", i),
			JTI:       fmt.Sprintf("jti-%d", i),
			Username:  username,
			ExpiresAt: expires,
			API:       isAPI,
		})
		if err != nil {
			t.Fatalf("创建会话失败: %v", err)
		}
	}
	if err := database.Close(); err != nil {
		t.Fatalf("关闭临时数据库失败: %v", err)
	}
	return home, username
}

func TestGenerateRandomPassword(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		pw, err := generateRandomPassword(resetPasswordLength)
		if err != nil {
			t.Fatalf("生成随机密码失败: %v", err)
		}
		if len(pw) != resetPasswordLength {
			t.Fatalf("密码长度 = %d，期望 %d", len(pw), resetPasswordLength)
		}
		if strings.ContainsAny(pw, "0Oo1Il") {
			t.Errorf("密码包含易混淆字符: %q", pw)
		}
		if seen[pw] {
			t.Errorf("生成出重复密码: %q", pw)
		}
		seen[pw] = true
	}
}

func TestResetAdminPassword(t *testing.T) {
	const oldPassword = "OldPassword!234"
	home, username := setupPanelDBWithAdmin(t, oldPassword)

	gotUser, newPassword, err := resetAdminPassword(home)
	if err != nil {
		t.Fatalf("resetAdminPassword 失败: %v", err)
	}
	if gotUser != username {
		t.Errorf("返回用户名 = %q，期望 %q", gotUser, username)
	}
	if len(newPassword) != resetPasswordLength {
		t.Errorf("新密码长度 = %d，期望 %d", len(newPassword), resetPasswordLength)
	}

	// 明文绝不能写进 panel.json。
	raw, err := os.ReadFile(filepath.Join(home, "data", "panel.json"))
	if err != nil {
		t.Fatalf("读取 panel.json 失败: %v", err)
	}
	if bytes.Contains(raw, []byte(newPassword)) {
		t.Errorf("panel.json 中出现了新密码明文")
	}

	database, err := db.Open(home)
	if err != nil {
		t.Fatalf("重新打开数据库失败: %v", err)
	}
	defer database.Close()

	u, err := database.GetUserByName(username)
	if err != nil {
		t.Fatalf("查询用户失败: %v", err)
	}
	if !auth.VerifyPassword(newPassword, u.Salt, u.PasswordHash) {
		t.Errorf("新密码验证失败")
	}
	if auth.VerifyPassword(oldPassword, u.Salt, u.PasswordHash) {
		t.Errorf("旧密码仍然有效")
	}

	sessions, err := database.ListSessions(username)
	if err != nil {
		t.Fatalf("查询会话失败: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("会话数 = %d，期望 2", len(sessions))
	}
	for _, s := range sessions {
		if !s.Revoked {
			t.Errorf("会话 %s（API=%v）未被吊销", s.JTI, s.API)
		}
	}
}

func TestResetAdminPasswordNoUser(t *testing.T) {
	home := t.TempDir()
	database, err := db.Open(home)
	if err != nil {
		t.Fatalf("打开空数据库失败: %v", err)
	}
	if _, err := database.PrimaryUser(); !errors.Is(err, db.ErrNoPrimaryUser) {
		t.Errorf("空库 PrimaryUser() 错误 = %v，期望 ErrNoPrimaryUser", err)
	}
	database.Close()

	_, _, err = resetAdminPassword(home)
	if err == nil || !strings.Contains(err.Error(), "面板尚未初始化") {
		t.Fatalf("无用户时重置错误 = %v，期望提示「面板尚未初始化」", err)
	}
}

func TestWaitForPIDsGone(t *testing.T) {
	// 本来就没有进程：立即成功。
	if !waitForPIDsGone(func() []int { return nil }, time.Second, time.Millisecond) {
		t.Errorf("无进程时 waitForPIDsGone 应返回 true")
	}

	// 前 3 次仍在，第 4 次消失：应在超时前等到并返回 true。
	calls := 0
	start := time.Now()
	ok := waitForPIDsGone(func() []int {
		calls++
		if calls < 4 {
			return []int{4321}
		}
		return nil
	}, time.Second, 2*time.Millisecond)
	if !ok || calls < 4 {
		t.Errorf("进程延迟消失场景返回 ok=%v, calls=%d", ok, calls)
	}

	// 一直不退出：短超时后必须返回 false，且不会死等。
	start = time.Now()
	ok = waitForPIDsGone(func() []int { return []int{4321} }, 30*time.Millisecond, 5*time.Millisecond)
	if ok {
		t.Errorf("超时场景不应返回 true")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("超时返回耗时过久: %v", elapsed)
	}
}

// TestRunResetPasswordFlow 用注入的依赖验证启停编排，不触碰真实进程与 systemctl。
func TestRunResetPasswordFlow(t *testing.T) {
	const oldPassword = "OldPassword!234"

	t.Run("非systemd运行中-停服改库后恢复并仅打印一次密码", func(t *testing.T) {
		home, _ := setupPanelDBWithAdmin(t, oldPassword)
		var events []string
		pids := []int{1234}
		deps := resetPasswordDeps{
			hasSystemd:    func() bool { return false },
			systemdActive: func() bool { return false },
			findPIDs:      func() []int { return pids },
			cliStop:       func() { events = append(events, "stop") },
			cliStart:      func() { events = append(events, "start") },
			waitExit: func(time.Duration) bool {
				events = append(events, "wait")
				pids = nil // 模拟旧进程优雅退出完成
				return true
			},
			resetDB: func(h string) (string, string, error) {
				events = append(events, "db")
				return resetAdminPassword(h)
			},
		}
		var out strings.Builder
		code := runResetPassword(home, &out, deps)
		if code != 0 {
			t.Fatalf("退出码 = %d，期望 0，输出:\n%s", code, out.String())
		}
		wantEvents := "stop,wait,db,start"
		if strings.Join(events, ",") != wantEvents {
			t.Errorf("事件顺序 = %v，期望 %s", events, wantEvents)
		}
		database, err := db.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		u, _ := database.GetUserByName("admin")
		database.Close()
		// 从输出中提取「新密码: xxx」那一行的密码，验证确实能登录且只出现一次。
		pw := extractPrintedPassword(t, out.String())
		if !auth.VerifyPassword(pw, u.Salt, u.PasswordHash) {
			t.Errorf("打印出的新密码无法通过 VerifyPassword")
		}
		if strings.Count(out.String(), pw) != 1 {
			t.Errorf("新密码在输出中出现次数不为 1:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "尽快") {
			t.Errorf("输出缺少修改密码提醒:\n%s", out.String())
		}
	})

	t.Run("原本未运行-改库后不启动", func(t *testing.T) {
		home, _ := setupPanelDBWithAdmin(t, oldPassword)
		started := false
		stopped := false
		deps := resetPasswordDeps{
			hasSystemd:    func() bool { return false },
			systemdActive: func() bool { return false },
			findPIDs:      func() []int { return nil },
			cliStop:       func() { stopped = true },
			cliStart:      func() { started = true },
			waitExit:      func(time.Duration) bool { return true },
			resetDB:       resetAdminPassword,
		}
		var out strings.Builder
		if code := runResetPassword(home, &out, deps); code != 0 {
			t.Fatalf("退出码 = %d，期望 0，输出:\n%s", code, out.String())
		}
		if started || stopped {
			t.Errorf("原本未运行时执行了启停: started=%v stopped=%v", started, stopped)
		}
		extractPrintedPassword(t, out.String()) // 确保密码正常打印
	})

	t.Run("停止超时-中止改库且不启动", func(t *testing.T) {
		home, _ := setupPanelDBWithAdmin(t, oldPassword)
		dbCalled, started := false, false
		deps := resetPasswordDeps{
			hasSystemd:    func() bool { return false },
			systemdActive: func() bool { return false },
			findPIDs:      func() []int { return []int{1234} },
			cliStop:       func() {},
			cliStart:      func() { started = true },
			waitExit:      func(time.Duration) bool { return false },
			resetDB: func(h string) (string, string, error) {
				dbCalled = true
				return resetAdminPassword(h)
			},
		}
		var out strings.Builder
		if code := runResetPassword(home, &out, deps); code == 0 {
			t.Fatalf("停止超时时退出码应为非 0，输出:\n%s", out.String())
		}
		if dbCalled || started {
			t.Errorf("停止失败后仍执行了改库或启动: db=%v start=%v", dbCalled, started)
		}
	})

	t.Run("systemd服务active但无PID-走systemctl停启", func(t *testing.T) {
		home, _ := setupPanelDBWithAdmin(t, oldPassword)
		var actions []string
		deps := resetPasswordDeps{
			hasSystemd:    func() bool { return true },
			systemdActive: func() bool { return true },
			findPIDs:      func() []int { return nil },
			runSystemctl:  func(action string) error { actions = append(actions, action); return nil },
			waitExit:      func(time.Duration) bool { return true },
			resetDB:       resetAdminPassword,
		}
		var out strings.Builder
		if code := runResetPassword(home, &out, deps); code != 0 {
			t.Fatalf("退出码 = %d，期望 0，输出:\n%s", code, out.String())
		}
		if strings.Join(actions, ",") != "stop,start" {
			t.Errorf("systemctl 调用 = %v，期望 [stop start]", actions)
		}
	})

	t.Run("systemctl停止失败-中止改库", func(t *testing.T) {
		home, _ := setupPanelDBWithAdmin(t, oldPassword)
		startCalled := false
		deps := resetPasswordDeps{
			hasSystemd:    func() bool { return true },
			systemdActive: func() bool { return true },
			findPIDs:      func() []int { return nil },
			runSystemctl: func(action string) error {
				if action == "start" {
					startCalled = true
				}
				return errors.New("模拟 systemctl 失败")
			},
			waitExit: func(time.Duration) bool { return true },
			resetDB:  resetAdminPassword,
		}
		var out strings.Builder
		if code := runResetPassword(home, &out, deps); code == 0 {
			t.Fatalf("systemctl 停止失败时退出码应为非 0")
		}
		if startCalled {
			t.Errorf("停止失败后不应执行 start")
		}
	})

	t.Run("安装目录为空-报错退出", func(t *testing.T) {
		deps := resetPasswordDeps{}
		var out strings.Builder
		if code := runResetPassword("", &out, deps); code == 0 {
			t.Fatalf("home 为空时退出码应为非 0")
		}
	})
}

func extractPrintedPassword(t *testing.T, out string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "新密码: ") {
			return strings.TrimSpace(strings.TrimPrefix(line, "新密码: "))
		}
	}
	t.Fatalf("输出中未找到新密码行:\n%s", out)
	return ""
}
