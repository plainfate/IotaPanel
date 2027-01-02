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

// Package config 负责加载面板核心的运行时配置。
// 配置来源：环境变量 -> PANEL_HOME/etc/.env（环境变量优先）。
package config

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Version 面板核心版本号（可用 ldflags 覆盖）。
// 0.3.15：初始化向导需一次性令牌、插件安装通道加固、密钥不再透传给插件、
// 插件层三平台（Linux/macOS/Windows）可编译。
const Version = "0.5.1.1"

type Config struct {
	Home        string        // PANEL_HOME 安装目录（用户自定义，不强制 /opt）
	ListenAddr  string        // 面板 HTTP 监听地址
	JWTSecret   string        // 会话签名密钥
	SetupToken  string        // 初始化向导一次性令牌（仅未初始化时有效）
	IdleTimeout time.Duration // 插件空闲退出时间
	PortLo      int           // 插件端口池下限
	PortHi      int           // 插件端口池上限
	TrustProxy  bool          // PANEL_TRUST_PROXY：部署在受信反代之后才信任 X-Forwarded-* 头
}

// Load 读取环境变量与 .env 文件，构造配置。
// PANEL_HOME 的确定顺序：
//  1. 环境变量 PANEL_HOME（systemd EnvironmentFile / 手动 export 优先）
//  2. .env 文件中的 PANEL_HOME
//  3. 按可执行文件位置推导（<安装目录>/bin/panel -> 安装目录）
//  4. 兜底 /data/panel
//
// 若 JWT_SECRET 缺失则自动生成并持久化到 .env。
//
// 安全要点：.env 只解析到内存映射，**绝不**写入进程环境（旧的 os.Setenv 做法会让
// JWT_SECRET 通过 os.Environ() 泄漏给每一个插件子进程）。插件侧另有白名单过滤，
// 见 plugins.Manager.Start。
func Load() (*Config, error) {
	home := os.Getenv("PANEL_HOME")
	if home == "" {
		home = deriveHomeFromExecutable()
	}
	if home == "" {
		home = "/data/panel"
	}
	// 两阶段读取：
	//   1) 先定位 <home>/etc/.env；
	//   2) 若该文件用 PANEL_HOME 指向了另一个目录，则改读那个目录的 .env。
	// 旧实现用 getVar 判断「是否被 .env 改写」——而 getVar 在环境变量为空时返回的正是
	// fileVars 里的值，条件恒假，于是重读分支是死代码：后续 LISTEN_ADDR / JWT_SECRET /
	// PORT_* 仍从旧目录读，与 .env 里声明的 PANEL_HOME 不一致（改了目录却像没改）。
	fileVars := parseEnvFile(filepath.Join(home, "etc", ".env"))
	if v := fileVars["PANEL_HOME"]; v != "" && filepath.Clean(v) != filepath.Clean(home) {
		home = v
		fileVars = parseEnvFile(filepath.Join(home, "etc", ".env"))
	}

	cfg := &Config{
		Home: home,
		// 默认 ":8787"：在全部网卡上监听（IPv4 + IPv6 双栈）。
		// 仅本机调试可设 127.0.0.1:8787；仅 IPv4 全接口可设 0.0.0.0:8787。
		ListenAddr:  envOrFile(fileVars, "LISTEN_ADDR", ":8787"),
		JWTSecret:   getVar(fileVars, "JWT_SECRET"),
		SetupToken:  getVar(fileVars, "PANEL_SETUP_TOKEN"),
		IdleTimeout: 5 * time.Minute,
		PortLo:      19000,
		PortHi:      19999,
	}
	if v := getVar(fileVars, "IDLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.IdleTimeout = d
		}
	}
	if v := getVar(fileVars, "PORT_START"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.PortLo = n
		}
	}
	if v := getVar(fileVars, "PORT_END"); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
			cfg.PortHi = n
		}
	}
	if cfg.PortLo > cfg.PortHi {
		return nil, fmt.Errorf("端口池配置无效: PORT_START(%d) 大于 PORT_END(%d)", cfg.PortLo, cfg.PortHi)
	}
	// 仅当面板部署在受信反向代理之后才信任 X-Forwarded-* 头（CSRF 校验 / 协议推断用）。
	// 直连模式（默认）忽略这些头，防止客户端伪造头绕过 Origin 校验。
	if v := getVar(fileVars, "PANEL_TRUST_PROXY"); v == "1" || strings.EqualFold(v, "true") {
		cfg.TrustProxy = true
	}

	if cfg.JWTSecret == "" {
		secret, err := generateSecret()
		if err != nil {
			return nil, err
		}
		cfg.JWTSecret = secret
		if err := SetEnvVar(home, "JWT_SECRET", secret); err != nil {
			return nil, fmt.Errorf("写入 JWT_SECRET 失败: %w", err)
		}
	}
	return cfg, nil
}

// EnsureSetupToken 确保「初始化向导令牌」存在：已存在则复用，否则生成并持久化。
// 该令牌只在面板尚未初始化时有意义（见 api.Server.setupAuth）。
//
// 关于 setupDoneMarker：初始化完成后除了清空 PANEL_SETUP_TOKEN，还会写入这个标记。
// 否则若运维用 systemd 的 Environment=PANEL_SETUP_TOKEN=… 注入过令牌，
// 进程重启后环境变量又回来了，旧令牌会「复活」——标记让这种来源的旧令牌不再被采用，
// 同时在数据被清空（需要重新初始化）时仍能重新生成新令牌，不会锁死面板。
func EnsureSetupToken(home string) (string, error) {
	fileVars := parseEnvFile(filepath.Join(home, "etc", ".env"))
	if fileVars["PANEL_SETUP_DONE"] == "1" {
		// 重新初始化：撤掉标记。撤不掉就返回错误，避免向导令牌与标记状态不一致。
		if err := SetEnvVar(home, "PANEL_SETUP_DONE", ""); err != nil {
			return "", err
		}
	} else if v := os.Getenv("PANEL_SETUP_TOKEN"); v != "" {
		return v, nil
	} else if v := fileVars["PANEL_SETUP_TOKEN"]; v != "" {
		return v, nil
	}
	tok, err := generateSecret()
	if err != nil {
		return "", err
	}
	if err := SetEnvVar(home, "PANEL_SETUP_TOKEN", tok); err != nil {
		return "", err
	}
	return tok, nil
}

// InvalidateSetupToken 在初始化完成后作废向导令牌
// （.env 中该行清空 + 写入「已初始化」标记 + 从进程环境移除）。
func InvalidateSetupToken(home string) error {
	if err := SetEnvVar(home, "PANEL_SETUP_TOKEN", ""); err != nil {
		return err
	}
	if err := SetEnvVar(home, "PANEL_SETUP_DONE", "1"); err != nil {
		return err
	}
	return os.Unsetenv("PANEL_SETUP_TOKEN")
}

// ListenOnAllInterfaces 判断监听地址是否对所有网卡开放
// （":8787"、"0.0.0.0:8787"、"[::]:8787" 都算）。
// 面板默认就是这种配置，但它是明文 HTTP：启动日志要据此给出醒目提醒，
// 否则「装完能打开」的顺手会掩盖「整个面板暴露在网段内」的事实。
func ListenOnAllInterfaces(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return host == "" || host == "0.0.0.0" || host == "::"
}

// SetEnvVar 写入/更新 .env 中的某个键值（设置页改端口等场景用）。
func SetEnvVar(home, key, value string) error {
	return saveEnvVar(filepath.Join(home, "etc", ".env"), key, value)
}

// parseEnvFile 解析 KEY=VALUE 格式的 .env 为内存映射（不修改进程环境）。
// 文件不存在或无法读取时返回空映射。
func parseEnvFile(path string) map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if k != "" {
			out[k] = v
		}
	}
	return out
}

// getVar 读取配置项：进程环境优先，其次 .env 文件。
func getVar(fileVars map[string]string, key string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fileVars[key]
}

// envOrFile 读取配置项并提供默认值。
func envOrFile(fileVars map[string]string, key, def string) string {
	if v := getVar(fileVars, key); v != "" {
		return v
	}
	return def
}

// 向 .env 写入或更新一个键值。
func saveEnvVar(path, key, value string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lines := []string{}
	if data, err := os.ReadFile(path); err == nil {
		found := false
		for _, ln := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(ln)
			if strings.HasPrefix(trimmed, key+"=") {
				lines = append(lines, key+"="+value)
				found = true
				continue
			}
			lines = append(lines, ln)
		}
		if !found {
			lines = append(lines, key+"="+value)
		}
	} else {
		lines = append(lines, key+"="+value)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	// 文件已存在时 WriteFile 不会收紧权限，这里显式再 chmod 一次，
	// 避免历史上以 0644 创建的 .env（含 JWT_SECRET）一直宽权限。
	// Windows 上 Chmod 仅影响只读位，属无害操作。
	return os.Chmod(path, 0o600)
}

func generateSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// deriveHomeFromExecutable 根据二进制位置推导安装目录：
// 标准布局为 <安装目录>/bin/panel，故取其父目录的父目录。
func deriveHomeFromExecutable() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	dir := filepath.Dir(exe) // .../bin
	if filepath.Base(dir) != "bin" {
		return ""
	}
	parent := filepath.Dir(dir)
	// 根目录（Unix "/" 或 Windows "C:\"）不能再上溯，视为推导失败
	if parent == dir || parent == "." {
		return ""
	}
	return parent
}
