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

// mcp-agent：MCP 服务器插件（读 + 写）。
// AI 客户端经 HTTP POST /mcp（JSON-RPC 2.0，Authorization: Bearer <token>）连接。
// 工具：
//
//	只读：get_status / list_plugins / get_logs / get_metrics
//	写操作（需面板管理员凭据，见 config.yaml）：plugin_action（start/stop/restart/keepalive）
//	高危（默认关闭）：run_command（config.yaml 设 allow_shell: true 才可用）
package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type Manifest struct {
	Name    string `yaml:"name"`
	Title   string `yaml:"title"`
	Version string `yaml:"version"`
}

// Config 插件配置（运行期形态；磁盘形态见 fileConfig）。
//
// AdminPassword 是解密后的内存值：yaml 标签故意写成 "-"，
// 这样即使将来有人误用 yaml.Marshal(cfg) 也绝不会把明文密码写进任何文件。
type Config struct {
	PanelAddr     string `yaml:"-" json:"panel_addr"`     // 面板地址（写操作调用其 API）
	AdminUser     string `yaml:"-" json:"admin_user"`     // 面板管理员用户名
	AdminPassword string `yaml:"-" json:"admin_password"` // 面板管理员密码（仅内存持有，落盘走 admin_password_enc）
	AllowShell    bool   `yaml:"-" json:"allow_shell"`    // 是否开放 run_command（高危，默认关）
	EnableRead    bool   `yaml:"-" json:"enable_read"`    // 只读工具开关（默认开）
	EnableWrite   bool   `yaml:"-" json:"enable_write"`   // 写操作 plugin_action 开关（默认开）
}

// fileConfig 是 config.yaml 的磁盘形态。
// 之所以和 Config 分开：明文密码字段必须在「读」时兼容旧版本、在「写」时永远不产出，
// 同一个结构体做不到只读不写，分开后 admin_password 只能被 Unmarshal 填进来。
type fileConfig struct {
	PanelAddr        string `yaml:"panel_addr"`
	AdminUser        string `yaml:"admin_user"`
	AdminPassword    string `yaml:"admin_password,omitempty"`     // 旧字段：只读，写出时永远为空
	AdminPasswordEnc string `yaml:"admin_password_enc,omitempty"` // base64(nonce||密文+tag)，AES-256-GCM
	AllowShell       bool   `yaml:"allow_shell"`
	EnableRead       bool   `yaml:"enable_read"`
	EnableWrite      bool   `yaml:"enable_write"`
}

const defaultConfig = `# mcp-agent 配置（写操作需要面板管理员凭据）
panel_addr: 127.0.0.1:8787
admin_user: admin
# 管理员密码：插件保存时自动改用下面这条加密字段（密钥来自 $PANEL_HOME/etc/.env 的 JWT_SECRET）。
# 手写明文 admin_password 仍被接受，但插件启动或下次保存配置时会立即加密迁移并删掉明文。
admin_password: ""
enable_read: true
enable_write: true
# 高危：设为 true 后开放 run_command（AI 可直接执行 shell 命令）
allow_shell: false
`

// errNoJWTSecret 表示无法加密管理员密码。
// 文案里刻意不带任何密码内容：它既会回给配置页，也会写进插件日志。
var errNoJWTSecret = errors.New("读不到面板 JWT_SECRET（$PANEL_HOME/etc/.env），已拒绝以明文保存管理员密码；请先启动一次面板生成该文件，或先在配置里清空管理员密码")

func loadConfig(home, dir string) Config {
	p := filepath.Join(dir, configFileName)
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if writeErr := os.WriteFile(p, []byte(defaultConfig), 0o600); writeErr != nil {
				log.Printf("[mcp-agent] 生成默认配置失败（%s）: %v", p, writeErr)
			} else {
				if chmodErr := os.Chmod(p, 0o600); chmodErr != nil { // 文件已存在时 WriteFile 不改权限
					log.Printf("[mcp-agent] 收紧默认配置权限失败（%s）: %v", p, chmodErr)
				}
				log.Printf("[mcp-agent] 已生成默认配置: %s（填 admin_password 启用写操作）", p)
			}
		} else {
			log.Printf("[mcp-agent] 读取配置失败，使用默认配置: %v", err)
		}
		raw = []byte(defaultConfig)
	}
	var fc fileConfig
	if err := yaml.Unmarshal(raw, &fc); err != nil {
		log.Printf("[mcp-agent] 配置解析失败，使用默认配置: %v", err)
		raw = []byte(defaultConfig)
		fc = fileConfig{}
		if derr := yaml.Unmarshal(raw, &fc); derr != nil {
			// 默认配置文本本身损坏属于代码错误；至少保证读写工具按默认开启。
			log.Printf("[mcp-agent] 默认配置解析失败，回退到内置默认开关: %v", derr)
			fc.EnableRead = true
			fc.EnableWrite = true
		}
	}
	cfg := configFromFile(home, fc)
	// 兼容旧配置：文件里没有开关字段时默认开启（避免升级后工具全关）
	if !bytes.Contains(raw, []byte("enable_read")) {
		cfg.EnableRead = true
	}
	if !bytes.Contains(raw, []byte("enable_write")) {
		cfg.EnableWrite = true
	}
	return cfg
}

// readStoredConfig 供 GET /api/config 回显使用：绝不创建/改写文件（读接口不该有副作用），
// 也不因文件损坏而报错——回显不到就等于「还没配置」，页面会提示去填写。
func readStoredConfig(home, dir string) Config {
	fc, err := readFileConfig(filepath.Join(dir, configFileName))
	if err != nil {
		return Config{}
	}
	return configFromFile(home, fc)
}

// readFileConfig 读取 config.yaml 的磁盘形态；文件不存在时返回零值而不是错误。
func readFileConfig(path string) (fileConfig, error) {
	var fc fileConfig
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fc, nil
		}
		return fc, err
	}
	if err := yaml.Unmarshal(b, &fc); err != nil {
		return fileConfig{}, err
	}
	return fc, nil
}

// configFromFile 把磁盘形态解成运行期配置，并在这里完成「密文优先、旧明文兼容」。
// 解密失败绝不能静默变成空密码：那会让用户以为凭据已配好，实际写操作永远 401，
// 而日志里又什么都不说。所以每种失败都留一条可诊断的痕（但不含任何密码内容）。
func configFromFile(home string, fc fileConfig) Config {
	cfg := Config{
		PanelAddr:   fc.PanelAddr,
		AdminUser:   fc.AdminUser,
		AllowShell:  fc.AllowShell,
		EnableRead:  fc.EnableRead,
		EnableWrite: fc.EnableWrite,
	}
	if cfg.PanelAddr == "" {
		cfg.PanelAddr = "127.0.0.1:8787"
	}
	switch {
	case fc.AdminPasswordEnc != "":
		secret := panelJWTSecret(home)
		if secret == "" {
			log.Printf("[mcp-agent] 管理员密码是加密存储，但读不到 JWT_SECRET（%s）：写操作不可用（不会退回明文）", panelEnvPath(home))
			return cfg
		}
		pw, err := decryptAdminPassword(secret, fc.AdminPasswordEnc)
		if err != nil {
			log.Printf("[mcp-agent] 管理员密码解密失败: %v；请在配置页重新保存密码", err)
			return cfg
		}
		cfg.AdminPassword = pw
	case fc.AdminPassword != "":
		cfg.AdminPassword = fc.AdminPassword
		log.Printf("[mcp-agent] config.yaml 里是旧格式明文管理员密码，下次保存配置（或下次启动）时会自动加密迁移")
	}
	return cfg
}

// saveConfig 把运行期配置写回 config.yaml：明文密码字段永远不会被写出。
// 返回的 error 保证不含密码明文（它既进日志也回给配置页）。
func saveConfig(home, dir string, c Config) error {
	p := filepath.Join(dir, configFileName)
	old, err := readFileConfig(p)
	if err != nil {
		// 现有文件解析不了时拒绝覆盖：整份重写会把用户手写的字段（很可能包括密码）一起抹掉
		return fmt.Errorf("现有配置文件无法解析，已拒绝覆盖（请先修好 %s）: %w", configFileName, err)
	}
	out := fileConfig{
		PanelAddr:   c.PanelAddr,
		AdminUser:   c.AdminUser,
		AllowShell:  c.AllowShell,
		EnableRead:  c.EnableRead,
		EnableWrite: c.EnableWrite,
	}
	switch {
	case c.AdminPassword != "":
		enc, err := encryptAdminPassword(panelJWTSecret(home), c.AdminPassword)
		if err != nil {
			return err
		}
		out.AdminPasswordEnc = enc
	case old.AdminPasswordEnc != "":
		// 页面拿不到明文（掩码回显），空密码表示「保持不变」：原样继承密文，
		// 不重新加密——每次 nonce 都不同，无谓的重加密只会让 diff 变噪音。
		out.AdminPasswordEnc = old.AdminPasswordEnc
	case old.AdminPassword != "":
		// 旧格式明文：借这次保存完成迁移；没有密钥就拒绝，绝不把明文再写一遍
		enc, err := encryptAdminPassword(panelJWTSecret(home), old.AdminPassword)
		if err != nil {
			return err
		}
		out.AdminPasswordEnc = enc
		log.Printf("[mcp-agent] 已将旧格式明文管理员密码迁移为密文（config.yaml 不再含 admin_password）")
	}
	data, err := yaml.Marshal(&out)
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		return fmt.Errorf("写入失败: %w", err)
	}
	if err := os.Chmod(p, 0o600); err != nil { // 老文件可能是 0644：WriteFile 不会收紧已存在文件的权限
		return fmt.Errorf("设置配置文件权限失败: %w", err)
	}
	return nil
}

// migratePlaintextPassword 启动时把旧版本留下的明文管理员密码就地加密。
// 迁移失败（例如缺 JWT_SECRET）只告警不删除：删掉等于把写操作凭据弄丢，
// 而留着的明文风险已远小于「用户以为配好了实际全废」。
func migratePlaintextPassword(home, dir string) {
	p := filepath.Join(dir, configFileName)
	fc, err := readFileConfig(p)
	if err != nil || fc.AdminPassword == "" {
		return
	}
	enc, err := encryptAdminPassword(panelJWTSecret(home), fc.AdminPassword)
	if err != nil {
		log.Printf("[mcp-agent] 明文管理员密码暂未迁移（%v）：明文仍留在 %s 里，请尽快处理", err, configFileName)
		return
	}
	fc.AdminPasswordEnc = enc
	fc.AdminPassword = "" // omitempty：字段值为空，写盘后这一行就消失了
	data, err := yaml.Marshal(&fc)
	if err != nil {
		log.Printf("[mcp-agent] 明文管理员密码迁移失败（序列化）: %v", err)
		return
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		log.Printf("[mcp-agent] 明文管理员密码迁移失败（写入）: %v", err)
		return
	}
	if err := os.Chmod(p, 0o600); err != nil {
		log.Printf("[mcp-agent] 收紧配置文件权限失败（%s）: %v", p, err)
	}
	log.Printf("[mcp-agent] 已把 config.yaml 里的明文管理员密码迁移为 admin_password_enc（AES-256-GCM），明文已从磁盘移除")
}

// panelEnvPath 集中面板环境文件路径，避免各处各写一份（错一个目录就静默读不到 JWT_SECRET）。
func panelEnvPath(home string) string {
	return filepath.Join(home, "etc", ".env")
}

// panelJWTSecret 读取面板 .env 里的 JWT_SECRET（与面板核心同一份密钥来源）。
func panelJWTSecret(home string) string {
	return readEnv(panelEnvPath(home))["JWT_SECRET"]
}

// deriveConfigKey 由 JWT_SECRET 派生 AES-256 密钥。
// 必须走哈希而不是截断/补齐：JWT_SECRET 长度由面板决定（当前是 64 字符 hex），
// 直接切片会得到长度不足或含结构弱点的密钥；SHA-256 让任意长度输入都得到 32 字节。
// 前缀标签是域分离：同一个 JWT_SECRET 在别处派生的密钥不会与本配置通用。
func deriveConfigKey(jwtSecret string) []byte {
	sum := sha256.Sum256([]byte(passwordKeyLabel + jwtSecret))
	return sum[:]
}

// encryptAdminPassword 加密管理员密码：AES-256-GCM，输出 base64(nonce||密文+tag)。
// nonce 每次随机并随密文一起存：同一密码两次保存的密文不同，避免「密文相同=密码没变」这种观察。
func encryptAdminPassword(jwtSecret, plain string) (string, error) {
	if jwtSecret == "" {
		return "", errNoJWTSecret
	}
	block, err := aes.NewCipher(deriveConfigKey(jwtSecret))
	if err != nil {
		return "", fmt.Errorf("初始化加密算法失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		// nonce 复用会直接毁掉 GCM 的安全性，随机数取不到就只能失败
		return "", fmt.Errorf("生成随机 nonce 失败: %w", err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// decryptAdminPassword 解开 encryptAdminPassword 的结果。
// 错误串只说明「哪一步不对」，绝不带密文或明文内容：它最终会进日志，而日志可被面板 API 读走。
func decryptAdminPassword(jwtSecret, encoded string) (string, error) {
	if jwtSecret == "" {
		return "", errNoJWTSecret
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", errors.New("密文不是合法的 base64（配置可能被手工改坏）")
	}
	block, err := aes.NewCipher(deriveConfigKey(jwtSecret))
	if err != nil {
		return "", fmt.Errorf("初始化加密算法失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("初始化 GCM 失败: %w", err)
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("密文长度不足（配置可能被截断）")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", errors.New("解密失败（JWT_SECRET 可能已更换，或配置被篡改）")
	}
	return string(plain), nil
}
