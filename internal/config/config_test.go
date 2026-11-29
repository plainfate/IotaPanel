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

package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// panelEnvKeys 是 Load 会读取的全部进程环境变量。
// 这些测试共享同一个进程环境，必须逐个显式清空，否则本机 shell 里残留的
// PANEL_HOME / LISTEN_ADDR 会让断言随机通过或失败。
var panelEnvKeys = []string{
	"PANEL_HOME", "LISTEN_ADDR", "JWT_SECRET", "PANEL_SETUP_TOKEN",
	"IDLE_TIMEOUT", "PORT_START", "PORT_END", "PANEL_TRUST_PROXY",
}

// clearPanelEnv 把配置相关的环境变量置空（t.Setenv 会在用例结束时自动还原）。
// 注意：不能与 t.Parallel 同用——并行子测试共享进程环境，互相会踩。
func clearPanelEnv(t *testing.T) {
	t.Helper()
	for _, k := range panelEnvKeys {
		t.Setenv(k, "")
	}
}

// writeDotEnv 在 <home>/etc/.env 写入给定内容，返回 home。
func writeDotEnv(t *testing.T, home, content string) string {
	t.Helper()
	dir := filepath.Join(home, "etc")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建 %s 失败: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(content), 0o600); err != nil {
		t.Fatalf("写入 .env 失败: %v", err)
	}
	return home
}

// TestListenOnAllInterfaces 守住启动日志的「面板暴露在网段内」提醒条件：
// 判断错一个方向都难受——把 127.0.0.1 误判成全接口会天天误报，
// 把 :8787 / 0.0.0.0 / [::] 漏判则会让「整个面板对同网段开放」这件事被静默。
func TestListenOnAllInterfaces(t *testing.T) {
	cases := []struct {
		addr string
		want bool
	}{
		{":8787", true},
		{"0.0.0.0:8787", true},
		{"[::]:8787", true},
		{"127.0.0.1:8787", false},
		{"192.168.1.5:8787", false},
		{"[::1]:8787", false},
		{"", false},
		{"8787", false},   // 缺冒号：非法监听串
		{"::8787", false}, // 未加方括号的 IPv6，SplitHostPort 会失败
		{"坏地址", false},
	}
	for _, c := range cases {
		if got := ListenOnAllInterfaces(c.addr); got != c.want {
			t.Errorf("ListenOnAllInterfaces(%q) = %v，期望 %v", c.addr, got, c.want)
		}
	}
}

// TestLoadDefaults 守住「没有任何配置也不能崩」：默认监听必须仍是全接口 :8787
// （装完就能打开），并且缺失的 JWT_SECRET 要自动生成、立刻持久化，
// 否则每次重启都会换密钥，所有会话无端失效。
func TestLoadDefaults(t *testing.T) {
	clearPanelEnv(t)
	home := t.TempDir()
	t.Setenv("PANEL_HOME", home)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() 失败: %v", err)
	}
	if cfg.Home != home {
		t.Errorf("Home = %q，期望 %q", cfg.Home, home)
	}
	if cfg.ListenAddr != ":8787" {
		t.Errorf("ListenAddr = %q，期望默认 :8787", cfg.ListenAddr)
	}
	if cfg.PortLo != 19000 || cfg.PortHi != 19999 {
		t.Errorf("端口池 = %d-%d，期望默认 19000-19999", cfg.PortLo, cfg.PortHi)
	}
	if cfg.IdleTimeout != 5*time.Minute {
		t.Errorf("IdleTimeout = %v，期望默认 5m", cfg.IdleTimeout)
	}
	if cfg.TrustProxy {
		t.Error("TrustProxy = true，直连部署下默认必须是 false")
	}
	if len(cfg.JWTSecret) != 64 {
		t.Fatalf("JWTSecret 长度 = %d，期望 32 字节 hex（64 字符）", len(cfg.JWTSecret))
	}
	if got := parseEnvFile(filepath.Join(home, "etc", ".env"))["JWT_SECRET"]; got != cfg.JWTSecret {
		t.Errorf(".env 里的 JWT_SECRET = %q，期望与内存配置一致 %q（否则重启后所有会话失效）", got, cfg.JWTSecret)
	}
}

// TestLoadReadsDotEnv 守住 .env 各项真的被读进来（监听地址、空闲退出、端口池、受信反代）。
func TestLoadReadsDotEnv(t *testing.T) {
	clearPanelEnv(t)
	home := t.TempDir()
	writeDotEnv(t, home, strings.Join([]string{
		"LISTEN_ADDR=127.0.0.1:8899",
		"IDLE_TIMEOUT=90s",
		"PORT_START=20000",
		"PORT_END=20050",
		"PANEL_TRUST_PROXY=true",
		"JWT_SECRET=deadbeef",
	}, "\n"))
	t.Setenv("PANEL_HOME", home)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() 失败: %v", err)
	}
	if cfg.ListenAddr != "127.0.0.1:8899" {
		t.Errorf("ListenAddr = %q，期望 127.0.0.1:8899", cfg.ListenAddr)
	}
	if cfg.IdleTimeout != 90*time.Second {
		t.Errorf("IdleTimeout = %v，期望 90s", cfg.IdleTimeout)
	}
	if cfg.PortLo != 20000 || cfg.PortHi != 20050 {
		t.Errorf("端口池 = %d-%d，期望 20000-20050", cfg.PortLo, cfg.PortHi)
	}
	if !cfg.TrustProxy {
		t.Error("PANEL_TRUST_PROXY=true 未生效")
	}
	if cfg.JWTSecret != "deadbeef" {
		t.Errorf("JWTSecret = %q，期望沿用 .env 里的值", cfg.JWTSecret)
	}
	// 无效的时长/端口值应被忽略并退回默认，而不是把 0 或负数带进运行时
	writeDotEnv(t, home, "IDLE_TIMEOUT=nonsense\nPORT_START=abc\nPORT_END=-5\n")
	cfg, err = Load()
	if err != nil {
		t.Fatalf("Load() 失败（非法值应被忽略而不是报错）: %v", err)
	}
	if cfg.IdleTimeout != 5*time.Minute {
		t.Errorf("非法 IDLE_TIMEOUT 下 IdleTimeout = %v，期望退回默认 5m", cfg.IdleTimeout)
	}
	if cfg.PortLo != 19000 || cfg.PortHi != 19999 {
		t.Errorf("非法端口值下端口池 = %d-%d，期望退回默认 19000-19999", cfg.PortLo, cfg.PortHi)
	}
}

// TestLoadEnvBeatsDotEnv 守住「环境变量优先于 .env」：
// systemd/容器里用 Environment= 覆盖监听地址是最常见的运维动作，
// 一旦 .env 反过来赢，用户会陷入「改了不生效也说不出为什么」。
func TestLoadEnvBeatsDotEnv(t *testing.T) {
	clearPanelEnv(t)
	home := t.TempDir()
	writeDotEnv(t, home, "LISTEN_ADDR=127.0.0.1:1111\nPORT_END=19010\n")
	t.Setenv("PANEL_HOME", home)
	t.Setenv("LISTEN_ADDR", ":2222")
	t.Setenv("PORT_END", "19020")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() 失败: %v", err)
	}
	if cfg.ListenAddr != ":2222" {
		t.Errorf("ListenAddr = %q，期望环境变量的 :2222 优先", cfg.ListenAddr)
	}
	if cfg.PortHi != 19020 {
		t.Errorf("PortHi = %d，期望环境变量的 19020 优先", cfg.PortHi)
	}
}

// TestLoadFollowsPanelHomeInDotEnv 是刚修的回归：.env 里写 PANEL_HOME 指向另一个目录时，
// 后续配置必须从**那个目录**的 .env 读。
// 旧实现用 getVar 判断「是否被 .env 改写」，而 getVar 在环境变量为空时返回的正是
// .env 里的值，条件恒假，重读分支是死代码：用户把 PANEL_HOME 挪了目录，LISTEN_ADDR /
// JWT_SECRET / PORT_* 却还在按老目录读，表现成「改了目录像没改」。
func TestLoadFollowsPanelHomeInDotEnv(t *testing.T) {
	clearPanelEnv(t)
	oldHome := t.TempDir()
	newHome := t.TempDir()
	writeDotEnv(t, oldHome, "PANEL_HOME="+newHome+"\nLISTEN_ADDR=127.0.0.1:3333\n")
	writeDotEnv(t, newHome, "LISTEN_ADDR=0.0.0.0:4444\nJWT_SECRET=from-new-home\nPORT_END=19100\n")
	t.Setenv("PANEL_HOME", oldHome)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() 失败: %v", err)
	}
	if cfg.Home != newHome {
		t.Errorf("Home = %q，期望被 .env 里的 PANEL_HOME 改写成 %q", cfg.Home, newHome)
	}
	if cfg.ListenAddr != "0.0.0.0:4444" {
		t.Errorf("ListenAddr = %q，期望读新目录 .env 的 0.0.0.0:4444（老目录的是 127.0.0.1:3333）", cfg.ListenAddr)
	}
	if cfg.JWTSecret != "from-new-home" {
		t.Errorf("JWTSecret = %q，期望读新目录 .env 的值（否则迁目录后所有会话失效）", cfg.JWTSecret)
	}
	if cfg.PortHi != 19100 {
		t.Errorf("PortHi = %d，期望读新目录 .env 的 19100", cfg.PortHi)
	}
}

// TestLoadRejectsInvertedPortPool 守住端口池上下限颠倒时立刻报错：
// 静默接受会让 allocPortLocked 一个端口都分配不出来（循环一次都不进），
// 用户看到的是「所有插件都启动失败」而配置页毫无提示。
func TestLoadRejectsInvertedPortPool(t *testing.T) {
	clearPanelEnv(t)
	home := t.TempDir()
	writeDotEnv(t, home, "PORT_START=20000\nPORT_END=19000\n")
	t.Setenv("PANEL_HOME", home)

	cfg, err := Load()
	if err == nil {
		t.Fatalf("Load() 未报错，期望拒绝 PORT_START > PORT_END（得到配置 %+v）", cfg)
	}
	msg := err.Error()
	if !strings.Contains(msg, "PORT_START") || !strings.Contains(msg, "PORT_END") {
		t.Errorf("错误信息 = %q，期望点明 PORT_START 与 PORT_END", msg)
	}
	if !strings.Contains(msg, "20000") || !strings.Contains(msg, "19000") {
		t.Errorf("错误信息 = %q，期望带上两个冲突的取值便于排查", msg)
	}
}

// TestEnsureSetupTokenIdempotent 守住向导令牌的两条约定：
//  1. 幂等：同一台机器反复调用必须拿到同一个令牌，否则刷新初始化页就会 401；
//  2. 作废后必须真的空掉（.env 里该行为空、`panel status` 之类的读取不会再给出令牌），
//     并且 .env 权限收紧到 0600——这文件里有 JWT_SECRET，宽权限等于把会话签名密钥交给同机其它用户。
func TestEnsureSetupTokenIdempotent(t *testing.T) {
	clearPanelEnv(t)
	home := t.TempDir()

	first, err := EnsureSetupToken(home)
	if err != nil {
		t.Fatalf("EnsureSetupToken() 失败: %v", err)
	}
	if len(first) != 64 {
		t.Fatalf("令牌长度 = %d，期望 32 字节 hex（64 字符）", len(first))
	}
	second, err := EnsureSetupToken(home)
	if err != nil {
		t.Fatalf("第二次 EnsureSetupToken() 失败: %v", err)
	}
	if second != first {
		t.Errorf("第二次调用令牌 = %q，期望与第一次相同 %q", second, first)
	}
	envPath := filepath.Join(home, "etc", ".env")
	if got := parseEnvFile(envPath)["PANEL_SETUP_TOKEN"]; got != first {
		t.Errorf(".env 里的 PANEL_SETUP_TOKEN = %q，期望 %q", got, first)
	}

	if err := InvalidateSetupToken(home); err != nil {
		t.Fatalf("InvalidateSetupToken() 失败: %v", err)
	}
	if got := parseEnvFile(envPath)["PANEL_SETUP_TOKEN"]; got != "" {
		t.Errorf("作废后 .env 里的 PANEL_SETUP_TOKEN = %q，期望为空", got)
	}
	// 作废之后再要令牌，必须是一个全新的值（旧令牌不能复活）
	third, err := EnsureSetupToken(home)
	if err != nil {
		t.Fatalf("作废后 EnsureSetupToken() 失败: %v", err)
	}
	if third == first {
		t.Error("作废后重新生成的令牌与旧令牌相同，等于作废没生效")
	}

	// Windows 的 os.Chmod 只管只读位，Mode().Perm() 恒报 0666/0444，无法断言 0600；
	// 在 POSIX 上这条断言是真实有效的权限回归。
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(envPath)
		if err != nil {
			t.Fatalf("读取 .env 状态失败: %v", err)
		}
		if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf(".env 权限 = %04o，期望 0600（内含 JWT_SECRET，不能对同机其它用户可读）", perm)
		}
	}
}

// TestSetEnvVarReplacesKeyInPlace 守住 .env 的写入语义：
// 已存在的键必须原地替换（不能追加出第二份，否则 parseEnvFile 取到哪个全看行序），
// 其它键与注释必须原样保留（用户手写的配置不能被抹掉）。
func TestSetEnvVarReplacesKeyInPlace(t *testing.T) {
	home := t.TempDir()
	writeDotEnv(t, home, "# 手写注释\nJWT_SECRET=keep-me\nLISTEN_ADDR=127.0.0.1:1\nPORT_START=19500\n")

	if err := SetEnvVar(home, "LISTEN_ADDR", ":9000"); err != nil {
		t.Fatalf("SetEnvVar() 失败: %v", err)
	}
	if err := SetEnvVar(home, "LISTEN_ADDR", ":9001"); err != nil {
		t.Fatalf("二次 SetEnvVar() 失败: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(home, "etc", ".env"))
	if err != nil {
		t.Fatalf("读取 .env 失败: %v", err)
	}
	text := string(data)
	if n := strings.Count(text, "LISTEN_ADDR="); n != 1 {
		t.Errorf("LISTEN_ADDR 出现 %d 次，期望原地替换后只剩 1 次:\n%s", n, text)
	}
	if !strings.Contains(text, "LISTEN_ADDR=:9001") {
		t.Errorf("LISTEN_ADDR 未更新为 :9001:\n%s", text)
	}
	if !strings.Contains(text, "# 手写注释") {
		t.Errorf("注释被写丢失:\n%s", text)
	}
	if got := parseEnvFile(filepath.Join(home, "etc", ".env")); got["JWT_SECRET"] != "keep-me" || got["PORT_START"] != "19500" {
		t.Errorf("其它键被破坏: %v", got)
	}
}
